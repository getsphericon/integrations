package meta_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/meta"
)

const (
	token              = "secret-access-token"
	appSecret          = "secret-app-secret"
	verify             = "secret-verify-token"
	appID              = "670000000000001"
	numberID           = "104000000000001"
	messagingAccountID = "102000000000001"
)

var (
	credentials = map[string]string{"accessToken": token, "appId": appID, "appSecret": appSecret, "verifyToken": verify}
	settings    = map[string]string{"phoneNumberId": numberID, "messagingAccountId": messagingAccountID}
)

// each runs a case embedded and through the gRPC executor against one fixture.
func each(t *testing.T, handler http.Handler, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	registry := integrations.NewRegistry()
	if err := registry.Register(meta.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func callbackRequest(method, rawURL string, body []byte, signature string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{
		ProviderId: "meta", SettingsVersion: 2, Credentials: credentials, Url: rawURL, Method: method, Body: body,
	}
	if signature != "" {
		request.Headers = []*v1.CallbackHeader{{Name: "X-Hub-Signature-256", Values: [][]byte{[]byte(signature)}}}
	}
	return request
}

func sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func webhook(t *testing.T, executor integrations.Executor, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(),
		callbackRequest(http.MethodPost, "https://example.com/hook", []byte(body), sign([]byte(body))))
	if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
		t.Fatalf("want a verified webhook, got %v, %v", response, err)
	}
	return response
}

func change(field, value string) string {
	return fmt.Sprintf(`{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[{"field":%q,"value":%s}]}]}`, field, value)
}

func TestAnswersTheWebhookChallenge(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		verifyCallback := executor.(integrations.CallbackExecutor).VerifyCallback
		query := func(values url.Values) *v1.VerifyCallbackRequest {
			return callbackRequest(http.MethodGet, "https://example.com/hook?"+values.Encode(), nil, "")
		}
		response, err := verifyCallback(t.Context(), query(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verify}, "hub.challenge": {"1158201444"}}))
		if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
			string(response.GetChallenge().GetBody()) != "1158201444" || response.GetChallenge().GetContentType() != "text/plain" {
			t.Fatalf("want the challenge echoed, got %v, %v", response, err)
		}
		response, err = verifyCallback(t.Context(), query(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {"wrong"}, "hub.challenge": {"1"}}))
		if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || response.GetChallenge() != nil {
			t.Fatalf("want rejection of a wrong token, got %v, %v", response, err)
		}
		response, err = verifyCallback(t.Context(), query(url.Values{"hub.mode": {"subscribe"}, "hub.challenge": {"1"}}))
		if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
			t.Fatalf("want rejection of a missing token, got %v, %v", response, err)
		}
	})
}

func TestChecksWebhookSignatures(t *testing.T) {
	body := []byte(change("messages", `{"statuses":[]}`))
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		verifyCallback := executor.(integrations.CallbackExecutor).VerifyCallback
		for name, tc := range map[string]struct {
			request *v1.VerifyCallbackRequest
			want    v1.CallbackOutcome
		}{
			"good":      {callbackRequest(http.MethodPost, "https://example.com/hook", body, sign(body)), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
			"bad":       {callbackRequest(http.MethodPost, "https://example.com/hook", body, "sha256="+strings.Repeat("0", 64)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"missing":   {callbackRequest(http.MethodPost, "https://example.com/hook", body, ""), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no prefix": {callbackRequest(http.MethodPost, "https://example.com/hook", body, strings.TrimPrefix(sign(body), "sha256=")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"tampered":  {callbackRequest(http.MethodPost, "https://example.com/hook", append([]byte(" "), body...), sign(body)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"not json":  {callbackRequest(http.MethodPost, "https://example.com/hook", []byte("{"), sign([]byte("{"))), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			response, err := verifyCallback(t.Context(), tc.request)
			if err != nil || response.GetOutcome() != tc.want {
				t.Errorf("%s: want %v, got %v, %v", name, tc.want, response, err)
			}
		}
	})
}

func TestNormalizesDeliveryStatuses(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		response := webhook(t, executor, change("messages", `{"statuses":[
			{"id":"wamid.A","status":"sent","timestamp":"1700000000","recipient_id":"12025550101"},
			{"id":"wamid.A","status":"delivered","timestamp":"1700000001","recipient_id":"12025550101"},
			{"id":"wamid.A","status":"read","timestamp":"1700000002","recipient_id":"12025550101"},
			{"id":"wamid.B","status":"failed","timestamp":"1700000003","recipient_id":"12025550102","errors":[{"code":131050,"title":"private text"}]},
			{"id":"wamid.C","status":"failed","timestamp":"1700000003","recipient_user_id":"US.1","errors":[{"code":777}]},
			{"id":"wamid.A","status":"played","timestamp":"1700000004"}]}`))
		type notice struct {
			event, message, destination, code string
			status                            v1.DeliveryStatus
			kind                              v1.FailureKind
		}
		var got []notice
		for _, n := range response.GetWhatsapp().GetNotices() {
			got = append(got, notice{n.GetEventId(), n.GetMessageId(), n.GetDestination(), n.GetCode(), n.GetStatus(), n.GetFailureKind()})
		}
		want := []notice{
			{"wamid.A:delivered", "wamid.A", "+12025550101", "", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0},
			{"wamid.A:read", "wamid.A", "+12025550101", "", v1.DeliveryStatus_DELIVERY_STATUS_READ, 0},
			{"wamid.B:failed", "wamid.B", "+12025550102", "131050", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_OPTED_OUT},
			{"wamid.C:failed", "wamid.C", "", "777", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		}
		if fmt.Sprint(got) != fmt.Sprint(want) || len(response.GetWhatsapp().GetUpdates()) != 0 {
			t.Fatalf("want %v, got %v", want, got)
		}
	})
}

func TestNormalizesInboundMessages(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		response := webhook(t, executor, change("messages", `{"messages":[
			{"from":"12025550101","id":"wamid.IN1","timestamp":"1700000000","type":"text","text":{"body":"STOP"}},
			{"from":"12025550101","id":"wamid.IN2","timestamp":"1700000001","type":"button","button":{"payload":"unsubscribe","text":"Stop promotions"},"context":{"id":"wamid.OUT"}},
			{"from_user_id":"US.13491208655302741918","id":"wamid.IN3","timestamp":"1700000002","type":"text","text":{"body":"hello"}},
			{"from":"12025550101","id":"wamid.IN4","timestamp":"1700000003","type":"image","image":{"id":"1"}}]}`))
		updates := response.GetWhatsapp().GetUpdates()
		if len(updates) != 3 {
			t.Fatalf("want 3 updates, got %v", updates)
		}
		if updates[0].GetEventId() != "wamid.IN1" || updates[0].GetPhone() != "+12025550101" || updates[0].GetText() != "STOP" ||
			updates[0].GetOccurredAt().AsTime().Unix() != 1700000000 {
			t.Errorf("unexpected text update %v", updates[0])
		}
		button := updates[1].GetButton()
		if updates[1].GetEventId() != "wamid.IN2" || button.GetPayload() != "unsubscribe" || button.GetText() != "Stop promotions" || button.GetMessageId() != "wamid.OUT" {
			t.Errorf("unexpected button update %v", updates[1])
		}
		if updates[2].GetPhone() != "" || updates[2].GetUserId() != "US.13491208655302741918" || updates[2].GetText() != "hello" {
			t.Errorf("unexpected phone-less update %v", updates[2])
		}
	})
}

func TestNormalizesMarketingPreferences(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		body := change("user_preferences", `{"user_preferences":[
			{"wa_id":"12025550101","user_id":"US.1","category":"marketing_messages","value":"stop","timestamp":1700000000},
			{"wa_id":"12025550101","user_id":"US.1","category":"marketing_messages","value":"resume","timestamp":1700000100},
			{"user_id":"US.2","category":"marketing_messages","value":"stop","timestamp":1700000200},
			{"wa_id":"12025550103","category":"something_else","value":"stop","timestamp":1700000300}]}`)
		updates := webhook(t, executor, body).GetWhatsapp().GetUpdates()
		if len(updates) != 3 {
			t.Fatalf("want 3 updates, got %v", updates)
		}
		stop, resume := v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP, v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME
		if updates[0].GetMarketing() != stop || updates[0].GetPhone() != "+12025550101" || updates[0].GetUserId() != "US.1" ||
			updates[1].GetMarketing() != resume || updates[2].GetMarketing() != stop || updates[2].GetPhone() != "" || updates[2].GetUserId() != "US.2" {
			t.Errorf("unexpected updates %v", updates)
		}
		if updates[0].GetEventId() == updates[1].GetEventId() || updates[0].GetEventId() == "" {
			t.Errorf("distinct changes must have distinct event ids: %v", updates)
		}
		again := webhook(t, executor, body).GetWhatsapp().GetUpdates()
		for i := range updates {
			if again[i].GetEventId() != updates[i].GetEventId() {
				t.Errorf("a retry changed event id %q to %q", updates[i].GetEventId(), again[i].GetEventId())
			}
		}
	})
}

func TestIgnoresUnknownWebhookContent(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		for _, body := range []string{
			change("account_update", `{"event":"VERIFIED_ACCOUNT"}`),
			change("messages", `{"statuses":[{"id":"w","status":"mystery"}],"messages":[{"id":"w","type":"reaction"}],"new":1}`),
			`{"object":"page","entry":[]}`,
		} {
			response := webhook(t, executor, body)
			if response.GetResult() != nil {
				t.Errorf("unexpected facts from %s: %v", body, response)
			}
		}
	})
}

func TestOneWebhookCarriesNoticesAndUpdatesInOneCase(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		response := webhook(t, executor, change("messages", `{
			"statuses":[{"id":"wamid.A","status":"delivered","timestamp":"1700000001","recipient_id":"12025550101"}],
			"messages":[{"from":"12025550101","id":"wamid.IN1","timestamp":"1700000000","type":"text","text":{"body":"hi"}}]}`))
		events, ok := response.GetResult().(*v1.VerifyCallbackResponse_Whatsapp)
		if !ok || len(events.Whatsapp.GetNotices()) != 1 || len(events.Whatsapp.GetUpdates()) != 1 || response.GetChallenge() != nil {
			t.Fatalf("want one whatsapp case with a notice and an update, got %v", response)
		}
	})
}
