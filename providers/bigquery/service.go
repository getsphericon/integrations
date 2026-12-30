package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"
)

const (
	// tokenURL is Google's own. The token_uri of a pasted key is never used: whoever pastes a key would choose the
	// address the server calls.
	tokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // an address, no credential
	// The client that Google generates for this API is a module of some 400 MB, for a dozen requests.
	host       = "https://bigquery.googleapis.com/"
	sharedHost = "https://www.googleapis.com/"
	apiURL     = host + "bigquery/v2/"
	uploadURL  = host + "upload/bigquery/v2/"
	scope      = "https://www.googleapis.com/auth/bigquery"
)

// refusedError is what Google did not do, in the words of
// https://docs.cloud.google.com/bigquery/docs/error-messages. Its text is Google's reason alone: the message can
// quote a value.
type refusedError struct {
	status int
	reason string
	// message is only compared, never shown.
	message string
	// job is set when a job was accepted and failed.
	job   bool
	issue *v1.Issue
}

func (e *refusedError) Error() string { return "BigQuery refused: " + e.issue.GetKind().String() }

func refused(err error) *refusedError {
	refused, _ := errors.AsType[*refusedError](err)
	return refused
}

func missing(err error) bool {
	refused := refused(err)
	return refused != nil && (refused.reason == "notFound" || refused.reason == "" && refused.status == http.StatusNotFound)
}

func denied(err error) bool {
	return refused(err) != nil && refused(err).issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
}

// passing tells whether the request may have been carried out, or may be if it is sent again.
func passing(err error) bool {
	refused := refused(err)
	return refused != nil && !refused.job && refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
}

// limited tells whether a request was refused for the rate of requests alone. It has done nothing, and the rate is
// free again after seconds.
func limited(err error) bool {
	refused := refused(err)
	return refused != nil && refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED && refused.reason != quotaReason && refused.issue.GetRetryAfter() == nil
}

const quotaReason = "quotaExceeded"

// issueKind reads a reason. One that is not known leaves the answer to the status.
func issueKind(reason, message string) v1.IssueKind {
	switch reason {
	case "accessDenied":
		return v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	case "authError", "unauthenticated":
		return v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	// A quota of the customer's own is among them: it is free again the next day.
	case quotaReason, "rateLimitExceeded", "jobRateLimitExceeded", "userRateLimitExceeded", "apiLimitExceeded":
		return v1.IssueKind_ISSUE_KIND_THROTTLED
	// Google blocks an operation until its support is asked.
	case "accessNotConfigured", "SERVICE_DISABLED", "billingNotEnabled", "termsOfServiceNotAccepted", "blocked", "policyViolation",
		"billingTierLimitExceeded", "bytesBilledLimitExceeded", "notImplemented", "responseTooLarge":
		return v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	// Something changed under the call, or passes by itself, and the next call looks again.
	case "notFound", "duplicate", "conditionNotMet", "abortd", "aborted", "resourceInUse", "resourcesExceeded",
		"backendError", "internalError", "jobBackendError", "jobInternalError", "stopped", "timeout",
		"tableUnavailable", "storageUnusable", "streamingDataUnavailable", "vortexDataUnavailable":
		return v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	// These say what is wrong by the text alone. A preconditionFailed is a key that the organization asks for, or an
	// edition without a feature.
	case "invalid", "invalidQuery", "badRequest", "preconditionFailed":
		if contended(message) || strings.Contains(message, lateMessage) ||
			strings.Contains(message, "Destination deleted/expired") || strings.Contains(message, "streaming buffer") {
			return v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		}
		// Nobody but the customer can have changed a table so that a query of the feed fails.
		return v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return v1.IssueKind_ISSUE_KIND_UNSPECIFIED
}

// contended tells whether another change of the table went first:
// https://docs.cloud.google.com/bigquery/docs/troubleshoot-queries
func contended(message string) bool {
	message = strings.ToLower(message)
	return strings.Contains(message, "concurrent update") || strings.Contains(message, "concurrent conflicting update") || strings.Contains(message, "too many concurrent")
}

// failure reads an answer that carries an Issue.
func failure(answer exchange.Answer) *refusedError {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	result := &refusedError{status: answer.Status, issue: proto.CloneOf(answer.Issue)}
	// The status answers for a body that cannot be read.
	if json.Unmarshal(answer.Body, &body) != nil || answer.Status < 400 {
		return result
	}
	result.message = body.Error.Message
	if len(body.Error.Errors) != 0 {
		result.reason = body.Error.Errors[0].Reason
	}
	reasons := []string{result.reason}
	for _, detail := range body.Error.Details {
		reasons = append(reasons, detail.Reason)
	}
	slices.Reverse(reasons)
	for _, reason := range reasons {
		if kind := issueKind(reason, result.message); kind != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			result.issue.Kind = kind
			break
		}
	}
	return result
}

// session is one call, with a token of its own.
type session struct {
	*Adapter
	account

	token string
	// ahead is how far Google's clock is before this machine's. Google writes whole seconds, so it is a little low
	// and a deadline comes a little early.
	ahead time.Duration
	// cleanup is what a call that is over still takes to cancel its job, and then to drop its tables.
	cleanup time.Duration
}

// after is for what is to be done although the call is over.
func (s *session) after(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.cleanup)
}

// open exchanges a signed statement of the service account for a token.
// https://developers.google.com/identity/protocols/oauth2/service-account
func (a *Adapter) open(ctx context.Context, to account) (*session, error) {
	now := time.Now()
	statement := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": to.email, "scope": scope, "aud": tokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	statement.Header["kid"] = to.keyID
	signed, err := statement.SignedString(to.key)
	if err != nil {
		return nil, &refusedError{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed}}
	var token struct {
		AccessToken string `json:"access_token" exchange:"required"`
	}
	answer, err := a.service.Do(a.service.Request(ctx).SetFormDataFromValues(form), http.MethodPost, tokenURL, &token)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		result := &refusedError{status: answer.Status, issue: answer.Issue}
		// This address answers 400 to a key or a statement that it does not take.
		if answer.Status == http.StatusBadRequest {
			result.issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		}
		return nil, result
	}
	s := &session{Adapter: a, account: to, token: token.AccessToken, cleanup: 3 * time.Second}
	if at, err := http.ParseTime(answer.Header.Get("Date")); err == nil {
		s.ahead = time.Until(at)
	}
	return s, nil
}

// send sends one request with its headers and decodes the answer into output.
func (s *session) send(ctx context.Context, method, address string, headers map[string]string, body, output any) (exchange.Answer, error) {
	request := s.service.Request(ctx).SetAuthToken(s.token).SetHeaders(headers)
	if body != nil {
		request.SetBody(body)
	}
	answer, err := s.service.Do(request, method, address, output)
	if err == nil && answer.Issue != nil {
		err = failure(answer)
	}
	return answer, err
}

// call asks for path in the project, and waits for the limit of a rate.
func (s *session) call(ctx context.Context, method, path string, body, output any) error {
	return patiently(ctx, func() error {
		_, err := s.send(ctx, method, s.at(apiURL, path), nil, body, output)
		return err
	})
}

// patiently sends a request again that was refused for its rate. The limits are for 10 seconds or a minute, such as five
// changes of a table's description: https://docs.cloud.google.com/bigquery/quotas#standard_tables
func patiently(ctx context.Context, send func() error) error {
	for wait := time.Second; ; wait *= 2 {
		if err := send(); !limited(err) || wait > 8*time.Second || !pause(ctx, wait) {
			return err
		}
	}
}

func (s *session) at(base, path string) string {
	return base + "projects/" + url.PathEscape(s.project) + "/" + path
}

func (s *session) datasetPath() string { return "datasets/" + url.PathEscape(s.dataset) }

func (s *session) tablePath(name string) string {
	return s.datasetPath() + "/tables/" + url.PathEscape(name)
}

// pause waits, and tells whether the call still runs.
func pause(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
