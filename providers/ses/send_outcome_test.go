package ses_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/testing/protocmp"
)

func message(recipient string) *v1.SendEmailRequest {
	return &v1.SendEmailRequest{
		Account:      account(compatible),
		EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{recipient},
		Mime: []byte("Subject: private message\r\n\r\nPrivate body\r\n"),
	}
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendResult {
	return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func unconfirmed() *v1.SendResult {
	return &v1.SendResult{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

func TestSESSendsReturnTypedOutcomesWithoutRetrying(t *testing.T) {
	const detail = "private provider detail"
	for name, tc := range map[string]struct {
		status     int
		code, text string
		want       *v1.SendResult
	}{
		"refused message": {
			http.StatusBadRequest, "MessageRejected", detail,
			refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_REJECTED, v1.FailureKind_FAILURE_KIND_CONTENT),
		},
		"revoked authorization": {
			http.StatusForbidden, "ExpiredTokenException", detail,
			refused(v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION),
		},
		"suspended account": {
			http.StatusBadRequest, "AccountSuspendedException", detail,
			refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION),
		},
		"paused sending": {
			http.StatusBadRequest, "SendingPausedException", detail,
			refused(v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION),
		},
		"throttled": {
			http.StatusTooManyRequests, "TooManyRequestsException", "maximum sending rate exceeded",
			refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED),
		},
		"daily quota": {
			http.StatusTooManyRequests, "TooManyRequestsException", "daily message quota exceeded",
			refused(v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA),
		},
		"internal failure":                           {http.StatusInternalServerError, "InternalFailure", detail, unconfirmed()},
		"temporarily unavailable":                    {http.StatusServiceUnavailable, "ServiceUnavailable", detail, unconfirmed()},
		"temporarily unavailable, by its other name": {http.StatusServiceUnavailable, "ServiceUnavailableException", detail, unconfirmed()},
		"lost acknowledgement":                       {http.StatusGatewayTimeout, "", "gateway response after acceptance", unconfirmed()},
	} {
		t.Run(name, func(t *testing.T) {
			failure := answer(tc.status, tc.code, jsontest.Of(object{"message": tc.text}))
			each(t, failure, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, message("recipient@example.com"))
				assert.Empty(t, cmp.Diff(&v1.SendEmailResponse{Result: tc.want}, response, protocmp.Transform()))
				assert.Equal(t, []string{sendCall}, s.names(), "one delivery attempt")
			})
		})
	}
}
