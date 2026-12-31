package plivo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/plivo"
)

const (
	plivoAccount  = "MA2025RK4E639VJFZAGV"
	plivoToken    = "fixture-token"
	plivoMessage  = "150892a0-922a-11e7-b6f4-061564b78b75"
	plivoCallback = "https://example.com/hooks/fixture-key"
)

func plivoCredentials() map[string]string {
	return map[string]string{"authId": plivoAccount, "authToken": plivoToken}
}

func TestPlivoSendContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		id      string
	}{
		{"accepted", http.StatusAccepted, `{"message_uuid":["` + plivoMessage + `"]}`, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, 0, plivoMessage},
		{"refused", http.StatusUnauthorized, `{"error":"sensitive provider response"}`, v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, ""},
		{"gateway failure", http.StatusBadGateway, `{"error":"sensitive provider response"}`, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, ""},
		{"missing acceptance ID", http.StatusAccepted, `{"message_uuid":[]}`, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, token, _ := r.BasicAuth()
				var payload map[string]string
				err := json.NewDecoder(r.Body).Decode(&payload)
				if err != nil || user != plivoAccount || token != plivoToken || r.Method != "POST" ||
					r.URL.Path != "/v1/Account/"+plivoAccount+"/Message/" ||
					payload["src"] != "+12025550102" || payload["dst"] != "+12025550101" ||
					payload["text"] != "Example" || payload["url"] != plivoCallback || payload["method"] != "POST" {
					t.Error("unexpected Plivo send request")
				}
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprint(w, tc.body); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			defer fixture.Close()
			registry := executor.NewRegistry()
			if err := registry.Register(plivo.New(fixture.Client(), fixture.URL)); err != nil {
				t.Fatal(err)
			}
			for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
				t.Run(mode, func(t *testing.T) {
					response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
						Account:  &v1.Account{ProviderId: "plivo", SettingsVersion: 1, Access: integrations.ByCredentials(plivoCredentials())},
						Settings: map[string]string{"from": "+12025550102"},
						To:       "+12025550101", Body: "Example", DeliveryCallbackUrl: plivoCallback,
					})
					if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind || response.GetMessageId() != tc.id {
						t.Fatalf("unexpected result: %v, %v", response, err)
					}
				})
			}
		})
	}
}

// A request that found no connection has sent nothing.
func TestPlivoRefusesASendThatFoundNoConnection(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(plivo.New(nil, closed.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account:  &v1.Account{ProviderId: "plivo", SettingsVersion: 1, Access: integrations.ByCredentials(plivoCredentials())},
				Settings: map[string]string{"from": "+12025550102"}, To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE {
				t.Fatalf("unexpected result: %v, %v", response, err)
			}
		})
	}
}

func TestPlivoDeliveryCallbackContract(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(plivo.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			req := &v1.VerifyCallbackRequest{
				Account: &v1.Account{ProviderId: "plivo", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"authToken": plivoToken})}, Url: plivoCallback, Method: http.MethodPost,
				Headers: []*v1.CallbackHeader{
					{Name: "x-plivo-signature-v2", Values: [][]byte{[]byte("FY/coB3O7MVWam/gVlE4gpk8EHPzjS9prhiiiu/D66U=")}},
					{Name: "X-Plivo-Signature-V2-Nonce", Values: [][]byte{[]byte("05429567804466091622")}},
				},
				Body: []byte("MessageUUID=" + plivoMessage + "&Status=delivered&Type=sms&To=12025550101"),
			}
			result, err := executor.VerifyCallback(t.Context(), req)
			notices := result.GetSms().GetNotices()
			if err != nil || result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(notices) != 1 ||
				notices[0].GetMessageId() != plivoMessage || notices[0].GetDestination() != "+12025550101" ||
				notices[0].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED {
				t.Fatalf("expected verified delivery notice: %v, %v", result, err)
			}

			req.Body = []byte("MessageUUID=" + plivoMessage + "&Status=failed&Type=sms&To=12025550101&ErrorCode=200")
			result, err = executor.VerifyCallback(t.Context(), req)
			notices = result.GetSms().GetNotices()
			if err != nil || result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(notices) != 1 ||
				notices[0].GetEventId() != plivoMessage+"/failed" ||
				notices[0].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED ||
				notices[0].GetFailureKind() != v1.FailureKind_FAILURE_KIND_OPTED_OUT {
				t.Fatalf("expected verified delivery refusal: %v, %v", result, err)
			}

			req.Url = "https://example.com/hooks/another-key"
			result, err = executor.VerifyCallback(t.Context(), req)
			if err != nil || result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || len(result.GetSms().GetNotices()) != 0 {
				t.Fatalf("expected rejection for a different callback URL: %v, %v", result, err)
			}
		})
	}
}

func TestPlivoChecksAccountWithoutSending(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, _ := r.BasicAuth()
		if user != plivoAccount || token != plivoToken || r.Method != http.MethodGet || r.URL.Path != "/v1/Account/"+plivoAccount+"/" {
			t.Error("expected a read-only account request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, err := fmt.Fprintf(w, `{"auth_id":%q}`, plivoAccount); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer fixture.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(plivo.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}

	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: "plivo", SettingsVersion: 1, Access: integrations.ByCredentials(plivoCredentials())},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("expected valid account access: %v, %v", report, err)
			}
		})
	}
}
