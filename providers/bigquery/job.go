package bigquery

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	firstWait = 200 * time.Millisecond
	lastWait  = 2 * time.Second
	// mostFailures is how often in a row Google may not say how a job goes before the call gives up, after some 12
	// seconds. The next call begins again.
	mostFailures = 10
	// mostTries is how often a job is sent that fails for a reason of Google's own.
	mostTries = 4

	// lateMessage is the text with which a script ends itself.
	lateMessage = "the call that sent this is over"
)

// errUnknown ends a call without an Issue, which would say that the call is over: its job may still change the table.
var errUnknown = errors.New("BigQuery does not say how a job ended")

type jobReference struct {
	ProjectID string `json:"projectId"`
	JobID     string `json:"jobId"`
	Location  string `json:"location"`
}

type job struct {
	Status struct {
		State       string `json:"state" exchange:"required"`
		ErrorResult *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"errorResult"`
	} `json:"status"`
	Statistics struct {
		RowLevelSecurity struct {
			Applied bool `json:"rowLevelSecurityApplied"`
		} `json:"rowLevelSecurityStatistics"`
	} `json:"statistics"`
}

// newJob names a job before it is sent, so that one whose answer was lost can be found:
// https://docs.cloud.google.com/bigquery/docs/running-jobs#generate-jobid
func (s *session) newJob() jobReference {
	return jobReference{ProjectID: s.project, JobID: "warehouse_feed_" + rand.Text(), Location: s.location}
}

// deadline is the end of the call.
func deadline(ctx context.Context) time.Time {
	if at, set := ctx.Deadline(); set {
		return at
	}
	return time.Now().Add(integrations.MaxCallDuration)
}

// configuration adds the end of the call to what a job does. Google keeps to it as well as it can:
// https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/Job#jobconfiguration
func configuration(ctx context.Context, kind string, does map[string]any) map[string]any {
	left := max(time.Until(deadline(ctx)), time.Second)
	return map[string]any{"jobTimeoutMs": strconv.FormatInt(left.Milliseconds(), 10), kind: does}
}

// query runs statements to their end. Google asks to send a job that failed for a reason of its own again under a new
// name: https://docs.cloud.google.com/bigquery/docs/error-messages. What is sent here can run twice. After a conflict
// Google advises to wait for a minute. A try that fails costs nothing, so the first ones come earlier.
func (s *session) query(ctx context.Context, statements string) (*job, error) {
	wait := time.Second
	for try := 1; ; try++ {
		done, err := s.once(ctx, statements)
		failed := refused(err)
		if failed == nil || !failed.job {
			return done, err
		}
		again := limited(err)
		switch failed.reason {
		case "backendError", "internalError", "jobBackendError", "jobInternalError":
			again = true
		}
		conflict := contended(failed.message) || failed.reason == "abortd" || failed.reason == "aborted"
		if !conflict && (!again || try == mostTries) {
			return nil, err
		}
		if !pause(ctx, wait) {
			return nil, ctx.Err()
		}
		wait = min(wait*2, time.Minute)
	}
}

// once runs statements as one job.
func (s *session) once(ctx context.Context, statements string) (*job, error) {
	reference := s.newJob()
	insert := func() error {
		return s.call(ctx, http.MethodPost, "jobs", map[string]any{
			"jobReference": reference, "configuration": configuration(ctx, "query", map[string]any{"query": statements, "useLegacySql": false}),
		}, nil)
	}
	if err := insert(); err != nil && !passing(err) {
		return nil, err
	}
	return s.wait(ctx, reference, insert)
}

// wait follows a job to its end, and cancels it when the call ends first. A job that Google does not know is sent
// again: with its name it cannot run twice.
func (s *session) wait(ctx context.Context, reference jobReference, again func() error) (*job, error) {
	path := "jobs/" + reference.JobID
	location := "?location=" + url.QueryEscape(reference.Location)
	giveUp := func(err error) (*job, error) {
		after, cancel := s.after(ctx)
		defer cancel()
		// What cannot be cancelled ends itself, by the time it was given and the one that it looks at.
		_, _ = s.send(after, http.MethodPost, s.at(apiURL, path+"/cancel"+location), nil, nil, nil)
		return nil, err
	}
	failures := 0
	for wait := firstWait; ; wait = min(wait*3/2, lastWait) {
		done := new(job)
		_, err := s.send(ctx, http.MethodGet, s.at(apiURL, path+location), nil, nil, done)
		if missing(err) && again != nil {
			if err = again(); err != nil && refused(err) != nil && !passing(err) {
				return nil, err
			}
		}
		switch {
		case err == nil && done.Status.State == "DONE":
			if failed := done.Status.ErrorResult; failed != nil {
				kind := issueKind(failed.Reason, failed.Message)
				if kind == v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
				}
				return nil, &refusedError{reason: failed.Reason, message: failed.Message, job: true, issue: &v1.Issue{Kind: kind}}
			}
			return done, nil
		case err == nil:
			failures = 0
		// The job runs on while this call asks too often.
		case refused(err) == nil || refused(err).issue.GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED:
			failures++
		}
		if ctx.Err() == nil && failures == mostFailures {
			return giveUp(errUnknown)
		}
		if !pause(ctx, wait) {
			return giveUp(ctx.Err())
		}
	}
}

// change runs statements that change the rows of a table, as one transaction.
//
// A job can run on when its call is over, or begin only then. So a transaction that began after the call ends itself:
// CURRENT_TIMESTAMP is the time at which it began. The first statement that deletes takes the whole table, and a
// transaction that meets another one there fails, is taken back and sent again. So statements begin with one:
// https://docs.cloud.google.com/bigquery/docs/transactions
func (s *session) change(ctx context.Context, statements ...string) error {
	script := strings.Join(append([]string{"BEGIN TRANSACTION", s.inTime(ctx)}, statements...), ";\n") + ";\nCOMMIT TRANSACTION;"
	_, err := s.query(ctx, script)
	return err
}

// inTime fails after the end of the call. A SELECT is among the statements that Google lists for a transaction, and
// ASSERT is not.
func (s *session) inTime(ctx context.Context) string {
	return "SELECT IF(CURRENT_TIMESTAMP() < " + moment(deadline(ctx).Add(s.ahead)) + ", 0, ERROR('" + lateMessage + "'))"
}
