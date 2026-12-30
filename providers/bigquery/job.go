package bigquery

import (
	"context"
	"crypto/rand"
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
	// mostFailures is how often in a row Google may not say how a job goes before the call gives up, after about 12
	// seconds. The next call begins again.
	mostFailures = 10
	// cancelTime is what a call that is over still takes to cancel its job or to drop a table.
	cancelTime = 3 * time.Second

	// lateMessage is the text with which a transaction ends itself.
	lateMessage = "the call that sent this is over"
)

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

// query runs statements to their end.
func (s *session) query(ctx context.Context, statements string) (*job, error) {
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
		after, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTime)
		defer cancel()
		// What cannot be cancelled ends itself, by the time it was given and the one that it looks at.
		_ = s.call(after, http.MethodPost, path+"/cancel"+location, nil, nil)
		return nil, err
	}
	failures := 0
	for wait := firstWait; ; wait = min(wait*3/2, lastWait) {
		done := new(job)
		err := s.call(ctx, http.MethodGet, path+location, nil, done)
		if missing(err) && again != nil {
			err = again()
		}
		switch {
		case err != nil && ctx.Err() == nil && !passing(err):
			return nil, err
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
		default:
			failures++
		}
		if ctx.Err() == nil && failures == mostFailures {
			return giveUp(err)
		}
		if !pause(ctx, wait) {
			return giveUp(ctx.Err())
		}
	}
}

// change runs statements that change the rows of a table, as one transaction.
//
// A job can run on when its call is over, or begin only then. So the transaction first takes the table, by a DELETE
// that finds nothing, and then ends itself if it began after the call:
// https://docs.cloud.google.com/bigquery/docs/transactions
// CURRENT_TIMESTAMP is the time at which it began. A change that meets another one fails at once, and is sent again.
func (s *session) change(ctx context.Context, table string, partitioned bool, statements ...string) error {
	end := deadline(ctx).Add(s.ahead).UTC().Format("2006-01-02 15:04:05.000000")
	script := strings.Join(append([]string{
		"BEGIN TRANSACTION",
		s.touch(table, partitioned),
		"ASSERT CURRENT_TIMESTAMP() < TIMESTAMP '" + end + "+00' AS '" + lateMessage + "'",
	}, statements...), ";\n") + ";\nCOMMIT TRANSACTION;"
	_, err := s.alone(ctx, script)
	return err
}

// touch changes nothing, and takes all that a change of the table takes. The table can ask for a condition on its
// partitions: https://docs.cloud.google.com/bigquery/docs/querying-partitioned-tables#require_a_partition_filter_in_queries
func (s *session) touch(table string, partitioned bool) string {
	never := "FALSE"
	if partitioned {
		never = identifier(timeColumn) + " < TIMESTAMP '1970-01-01 00:00:00+00' AND FALSE"
	}
	return "DELETE FROM " + s.name(table) + " WHERE " + never
}

// alone sends statements again while another change of the table is under way.
func (s *session) alone(ctx context.Context, statements string) (*job, error) {
	for wait := firstWait; ; wait = min(wait*2, 4*lastWait) {
		done, err := s.query(ctx, statements)
		if failed := refused(err); failed == nil || !failed.job || !aborted(failed.message) {
			return done, err
		}
		if !pause(ctx, wait) {
			return nil, ctx.Err()
		}
	}
}
