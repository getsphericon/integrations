package exchange

import (
	"net/http"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Answer is what a service said.
type Answer struct {
	// Status is zero when the service gave no answer.
	Status int
	Header http.Header
	// Body is empty when it was cut off or longer than the limit.
	Body []byte
	// Issue is nil when the service did what it was asked.
	Issue *v1.Issue
	// unsent is a request that never found a connection.
	unsent bool
}

// Refuses tells whether a status says that a message was not taken. A timeout, a conflict and a request
// the service saw canceled leave that open, as does everything outside 4xx.
func Refuses(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, 499:
		return false
	}
	return status >= 400 && status < 500
}

// Failure is the result of a send that did not end in acceptance, by the status of its answer. An adapter
// whose service gives a closer reason answers with RefusedFor.
func (a Answer) Failure() *v1.SendResult {
	switch {
	case a.unsent:
		return Refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	case a.Status == 0:
		return Unconfirmed(v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT)
	case a.Status >= 200 && a.Status < 300:
		return Unconfirmed(v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE)
	case !Refuses(a.Status):
		return Unconfirmed(v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS)
	}
	return a.RefusedFor(statusKinds[a.Status])
}

// Refused tells whether the status of the answer says that the service has not taken the message, so that its
// body may give the reason.
func (a Answer) Refused() bool { return Refuses(a.Status) }

// RefusedFor is a refusal for a reason that the adapter read in the answer, with the wait the service asked for.
func (a Answer) RefusedFor(kind v1.FailureKind) *v1.SendResult {
	result := RefusedFor(kind)
	result.RetryAfter = RetryAfter(a.Header)
	return result
}

var statusKinds = map[int]v1.FailureKind{
	http.StatusBadRequest:          v1.FailureKind_FAILURE_KIND_VALIDATION,
	http.StatusUnprocessableEntity: v1.FailureKind_FAILURE_KIND_VALIDATION,
	http.StatusUnauthorized:        v1.FailureKind_FAILURE_KIND_AUTHENTICATION,
	http.StatusPaymentRequired:     v1.FailureKind_FAILURE_KIND_QUOTA,
	http.StatusForbidden:           v1.FailureKind_FAILURE_KIND_PERMISSION,
	http.StatusTooManyRequests:     v1.FailureKind_FAILURE_KIND_THROTTLED,
}

// Accepted is the result of a send that the service took.
func Accepted() *v1.SendResult {
	return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}
}

// Refused is the result of a send whose message was definitely not taken.
func Refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendResult {
	return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

// RefusedFor is a refusal by the service, with the diagnostic that goes with its kind.
func RefusedFor(kind v1.FailureKind) *v1.SendResult {
	diagnostic := v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	switch kind {
	case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		diagnostic = v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	case v1.FailureKind_FAILURE_KIND_PERMISSION:
		diagnostic = v1.Diagnostic_DIAGNOSTIC_FORBIDDEN
	case v1.FailureKind_FAILURE_KIND_QUOTA:
		diagnostic = v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED
	case v1.FailureKind_FAILURE_KIND_THROTTLED:
		diagnostic = v1.Diagnostic_DIAGNOSTIC_THROTTLED
	}
	return Refused(diagnostic, kind)
}

// Unconfirmed is the result of a send whose message the service may have taken.
func Unconfirmed(diagnostic v1.Diagnostic) *v1.SendResult {
	return &v1.SendResult{
		Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: diagnostic, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

// RetryAfter is the wait an answer asks for in seconds or by a date, nil when it names none. It is for a
// vendor's client, which reads its own answers; Do needs none.
func RetryAfter(header http.Header) *durationpb.Duration {
	value := header.Get("Retry-After")
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds > 0 {
		return &durationpb.Duration{Seconds: seconds}
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := time.Until(at); wait > 0 {
			return durationpb.New(wait)
		}
	}
	return nil
}
