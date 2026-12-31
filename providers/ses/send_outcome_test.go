package ses_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/ses"
)

func TestSESSendsReturnTypedOutcomesWithoutRetrying(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		status     int
		code, text string
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		{"refused message", 400, "MessageRejected", "private provider detail", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_MESSAGE_REJECTED, v1.FailureKind_FAILURE_KIND_CONTENT},
		{"revoked authorization", 403, "ExpiredTokenException", "private provider detail", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"suspended account", 400, "AccountSuspendedException", "private provider detail", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"paused sending", 400, "SendingPausedException", "private provider detail", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"throttled", 429, "TooManyRequestsException", "maximum sending rate exceeded", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		{"daily quota", 429, "TooManyRequestsException", "daily message quota exceeded", v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"internal failure", 500, "InternalFailure", "private provider detail", v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"temporarily unavailable", 503, "ServiceUnavailable", "private provider detail", v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"temporarily unavailable, by its other name", 503, "ServiceUnavailableException", "private provider detail", v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"lost acknowledgement", 504, "", "gateway response after acceptance", v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var requests atomic.Int32
			endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Amzn-Errortype", fixture.code)
				w.WriteHeader(fixture.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": fixture.text})
			}))
			t.Cleanup(endpoint.Close)
			registry := executor.NewRegistry()
			if err := registry.Register(ses.New(endpoint.Client())); err != nil {
				t.Fatal(err)
			}
			for mode, executor := range map[string]integrations.EmailExecutor{
				"embedded": registry, "remote": integrationstest.Remote(t, registry),
			} {
				t.Run(mode, func(t *testing.T) {
					before := requests.Load()
					got, err := executor.SendEmail(t.Context(), &v1.SendEmailRequest{
						Account: &v1.Account{
							ProviderId: ses.ID, SettingsVersion: 1,
							Access: integrations.ByCredentials(map[string]string{"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret", "endpoint": endpoint.URL}),
						},
						EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
						Mime: []byte("Subject: private message\r\n\r\nPrivate body\r\n"),
					})
					if err != nil || got.GetResult().GetOutcome() != fixture.outcome || got.GetResult().GetDiagnostic() != fixture.diagnostic || got.GetResult().GetFailureKind() != fixture.kind {
						t.Fatalf("unexpected outcome: %v, %v", got, err)
					}
					if attempts := requests.Load() - before; attempts != 1 {
						t.Fatalf("got %d delivery attempts, want one", attempts)
					}
				})
			}
		})
	}
}
