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

// Failure is why a message was not accepted.
type Failure struct {
	// Outcome is REFUSED when the service has not taken the message, UNCONFIRMED when it may have.
	Outcome    v1.SendOutcome
	Diagnostic v1.Diagnostic
	Kind       v1.FailureKind
	RetryAfter *durationpb.Duration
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

// Failure reads the answer to a send that did not end in acceptance, by its status. An adapter whose
// service gives a closer reason names it with As.
func (a Answer) Failure() Failure {
	unconfirmed := Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Kind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS}
	switch {
	case a.unsent:
		return Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE}
	case a.Status == 0:
		unconfirmed.Diagnostic = v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT
		return unconfirmed
	case a.Status >= 200 && a.Status < 300:
		unconfirmed.Diagnostic = v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE
		return unconfirmed
	case !Refuses(a.Status):
		unconfirmed.Diagnostic = v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
		return unconfirmed
	}
	return Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, RetryAfter: RetryAfter(a.Header)}.
		As(statusKinds[a.Status])
}

// Refused tells whether the service answered the send and has not taken the message. Only then does the
// answer give a reason to read.
func (a Answer) Refused() bool { return Refuses(a.Status) }

var statusKinds = map[int]v1.FailureKind{
	http.StatusBadRequest:          v1.FailureKind_FAILURE_KIND_VALIDATION,
	http.StatusUnprocessableEntity: v1.FailureKind_FAILURE_KIND_VALIDATION,
	http.StatusUnauthorized:        v1.FailureKind_FAILURE_KIND_AUTHENTICATION,
	http.StatusPaymentRequired:     v1.FailureKind_FAILURE_KIND_QUOTA,
	http.StatusForbidden:           v1.FailureKind_FAILURE_KIND_PERMISSION,
	http.StatusTooManyRequests:     v1.FailureKind_FAILURE_KIND_THROTTLED,
}

// As is the failure with a closer reason, and the diagnostic that goes with it.
func (f Failure) As(kind v1.FailureKind) Failure {
	f.Kind = kind
	switch kind {
	case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		f.Diagnostic = v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	case v1.FailureKind_FAILURE_KIND_PERMISSION:
		f.Diagnostic = v1.Diagnostic_DIAGNOSTIC_FORBIDDEN
	case v1.FailureKind_FAILURE_KIND_QUOTA:
		f.Diagnostic = v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED
	case v1.FailureKind_FAILURE_KIND_THROTTLED:
		f.Diagnostic = v1.Diagnostic_DIAGNOSTIC_THROTTLED
	default:
		f.Diagnostic = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	}
	return f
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
