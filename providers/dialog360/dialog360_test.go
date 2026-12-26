package dialog360_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/dialog360"
)

const (
	key      = "secret-api-key"
	secret   = "secret-platform-secret"
	numberID = "106540352242922"
	number   = "+12025550100"
)

var credentials = map[string]string{"phoneNumber": number, "apiKey": key, "webhookSecret": secret}

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// newRegistry registers the adapter with the handler in 360dialog's place.
func newRegistry(t *testing.T, handler http.HandlerFunc) *integrations.Registry {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := integrations.NewRegistry()
	if err := registry.Register(dialog360.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// each runs a case embedded and through the gRPC executor against one fixture.
func each(t *testing.T, handler http.HandlerFunc, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	registry := newRegistry(t, handler)
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func sendRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		ProviderId: "360dialog", SettingsVersion: 1, Credentials: credentials, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{
			Name: "order_update", Language: "en",
			BodyParameters: []*v1.WhatsAppParameter{{Text: "Ann"}},
			Header:         &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "A-1"}},
			UrlButtons:     []*v1.WhatsAppURLButton{{Index: 0, Suffix: "abc"}},
		},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	t.Helper()
	return executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), request)
}

func TestSendsTemplatesToTheMarketingEndpoint(t *testing.T) {
	const want = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"12025550101","type":"template",` +
		`"template":{"name":"order_update","language":{"code":"en"},"components":[` +
		`{"type":"header","parameters":[{"type":"text","text":"A-1"}]},` +
		`{"type":"body","parameters":[{"type":"text","text":"Ann"}]},` +
		`{"type":"button","sub_type":"url","index":0,"parameters":[{"type":"text","text":"abc"}]}]}}`
	for _, status := range []string{"accepted", "held_for_quality_assessment", "paused"} {
		t.Run(status, func(t *testing.T) {
			each(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.Host != "waba-v2.360dialog.io" || r.URL.Path != "/marketing_messages" ||
					r.Header.Get("D360-API-KEY") != key || r.Header.Get("Authorization") != "" ||
					r.Header.Get("Content-Type") != "application/json" || string(body) != want {
					t.Errorf("unexpected request %s %s %s", r.Method, r.URL, body)
				}
				_, _ = fmt.Fprintf(w, `{"messaging_product":"whatsapp","contacts":[{"input":"12025550101","wa_id":"12025550101"}],"messages":[{"id":"wamid.X","message_status":%q}]}`, status)
			}, func(t *testing.T, executor integrations.Executor) {
				response, err := send(t, executor, sendRequest())
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != "wamid.X" {
					t.Fatalf("want acceptance, got %v, %v", response, err)
				}
			})
		})
	}
}

func TestSendsNamedParameters(t *testing.T) {
	const want = `"components":[{"type":"header","parameters":[{"type":"text","parameter_name":"shop","text":"Acme"}]},` +
		`{"type":"body","parameters":[{"type":"text","parameter_name":"first_name","text":"Ann"}]},` +
		`{"type":"button","sub_type":"url","index":0,"parameters":[{"type":"text","parameter_name":"code","text":"abc"}]}]`
	each(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), want) {
			t.Errorf("unexpected body %s", body)
		}
		_, _ = io.WriteString(w, `{"messages":[{"id":"wamid.X"}]}`)
	}, func(t *testing.T, executor integrations.Executor) {
		request := sendRequest()
		request.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}}
		request.Template.BodyParameters = []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}}
		request.Template.UrlButtons = []*v1.WhatsAppURLButton{{Suffix: "abc", ParameterName: "code"}}
		response, err := send(t, executor, request)
		if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("want acceptance, got %v, %v", response, err)
		}
	})
}

func TestSendClassifiesRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		body       string
		code       int32
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		"wrong key":            {401, `{"error":"Invalid api token."}`, 0, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"balance":              {403, `{"error":"Sending is blocked","code":"insufficient_balance"}`, 0, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"blocked":              {403, `{"error":"The endpoint is blocked"}`, 0, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"wrapped code":         {400, `{"detail":{"error":{"message":"(#131055) Method not allowed","type":"OAuthException","code":131055}}}`, 131055, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"bare code":            {400, `{"error":{"code":132001}}`, 132001, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"unpaid number":        {400, `{"error":{"code":131042}}`, 131042, v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"not marketing":        {400, `{"error":{"code":134100}}`, 134100, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"unknown code":         {400, `{"error":{"code":135000}}`, 135000, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"rate limit prose":     {400, `{"error":"You have exceeded the endpoint rate limit."}`, 0, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"payment prose":        {400, `{"meta":{"success":false,"http_code":400,"developer_message":"Could not send message due to lack of payment."}}`, 0, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"other prose":          {400, `{"error":"Your WhatsApp for Business API has been disabled"}`, 0, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"throughput, no body":  {429, ``, 0, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"unauthorized no JSON": {401, `nope`, 0, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answer(tc.status, tc.body), func(t *testing.T, executor integrations.Executor) {
				response, err := send(t, executor, sendRequest())
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED || response.GetDiagnostic() != tc.diagnostic ||
					response.GetFailureKind() != tc.kind || response.GetErrorCode() != tc.code || response.GetMessageId() != "" {
					t.Fatalf("want %v/%v with code %d, got %v, %v", tc.diagnostic, tc.kind, tc.code, response, err)
				}
			})
		})
	}
}

func TestSendLeavesAcceptanceUnknown(t *testing.T) {
	var calls atomic.Int32
	drop := func(w http.ResponseWriter, _ *http.Request) {
		hijack, _, _ := w.(http.Hijacker).Hijack()
		_ = hijack.Close()
	}
	for name, tc := range map[string]struct {
		handler    http.HandlerFunc
		diagnostic v1.Diagnostic
	}{
		"dropped":       {drop, v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT},
		"server error":  {answer(502, `{"error":"WhatsApp for Business API not available"}`), v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"redirect":      {answer(302, ``), v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"garbled":       {answer(200, `{`), v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"no message id": {answer(200, `{"messages":[]}`), v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tc.handler(w, r)
			}, func(t *testing.T, executor integrations.Executor) {
				calls.Store(0)
				response, err := send(t, executor, sendRequest())
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED || response.GetDiagnostic() != tc.diagnostic ||
					response.GetFailureKind() != v1.FailureKind_FAILURE_KIND_AMBIGUOUS || calls.Load() != 1 {
					t.Fatalf("want unknown acceptance after one call, got %v, %v, %d calls", response, err, calls.Load())
				}
			})
		})
	}
}

func TestSendRefusesBadSettingsWithoutACall(t *testing.T) {
	var calls atomic.Int32
	each(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) }, func(t *testing.T, executor integrations.Executor) {
		for _, incomplete := range []map[string]string{
			{"apiKey": key},
			{"phoneNumber": number},
			{"phoneNumber": number, "apiKey": "two words"},
			{"phoneNumber": "+1 202-555-0100", "apiKey": key},
			{"phoneNumber": "12025550100", "apiKey": key},
		} {
			request := sendRequest()
			request.Credentials = incomplete
			response, err := send(t, executor, request)
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
				t.Errorf("want invalid settings, got %v, %v", response, err)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("a refused request reached the provider %d times", calls.Load())
		}
	})
}

func sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func callbackRequest(method, body, signature string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{
		ProviderId: "360dialog", SettingsVersion: 1, Credentials: credentials, Url: "https://example.com/hook",
		Method: method, Body: []byte(body),
	}
	if signature != "" {
		request.Headers = []*v1.CallbackHeader{{Name: "X-360dialog-Signature", Values: [][]byte{[]byte(signature)}}}
	}
	return request
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func change(field, value string) string {
	return fmt.Sprintf(`{"object":"whatsapp_business_account","entry":[{"id":"WABA_ID","changes":[{"field":%q,"value":%s}]}]}`, field, value)
}

func TestChecksWebhookSignatures(t *testing.T) {
	body := change("messages", `{"statuses":[]}`)
	signature := sign([]byte(body))
	noSecret := callbackRequest(http.MethodPost, body, signature)
	noSecret.Credentials = map[string]string{"apiKey": key}
	each(t, http.NotFound, func(t *testing.T, executor integrations.Executor) {
		for name, tc := range map[string]struct {
			request *v1.VerifyCallbackRequest
			want    v1.CallbackOutcome
		}{
			"good":      {callbackRequest(http.MethodPost, body, signature), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
			"bad":       {callbackRequest(http.MethodPost, body, strings.Repeat("0", 64)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"missing":   {callbackRequest(http.MethodPost, body, ""), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"prefixed":  {callbackRequest(http.MethodPost, body, "sha256="+signature), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"tampered":  {callbackRequest(http.MethodPost, " "+body, signature), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no secret": {noSecret, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"not json":  {callbackRequest(http.MethodPost, "{", sign([]byte("{"))), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"challenge": {callbackRequest(http.MethodGet, "", ""), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			if response := verify(t, executor, tc.request); response.GetOutcome() != tc.want {
				t.Errorf("%s: want %v, got %v", name, tc.want, response)
			}
		}
	})
}

// What can be read of a webhook is taken and the loss is told, as with Meta.
func TestTakesWhatItCanReadOfAWebhook(t *testing.T) {
	body := `{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{` +
		`"statuses":[{"id":"w1","status":"delivered","timestamp":"soon"},{"id":"w2","status":"delivered","timestamp":"1700000000"}]}}]}]}`
	each(t, answer(http.StatusOK, ""), func(t *testing.T, executor integrations.Executor) {
		response := verify(t, executor, callbackRequest(http.MethodPost, body, sign([]byte(body))))
		notices := response.GetWhatsapp().GetNotices()
		if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || !response.GetIncomplete() ||
			len(notices) != 1 || notices[0].GetMessageId() != "w2" {
			t.Fatalf("want the readable status of an incomplete webhook, got %v", response)
		}
	})
}

// The payloads are those of 360dialog's webhook reference.
func TestNormalizesWebhooks(t *testing.T) {
	each(t, http.NotFound, func(t *testing.T, executor integrations.Executor) {
		read := func(body string) *v1.VerifyCallbackResponse {
			response := verify(t, executor, callbackRequest(http.MethodPost, body, sign([]byte(body))))
			if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
				t.Fatalf("want a verified webhook, got %v", response)
			}
			return response
		}
		failed := read(change("messages", `{"statuses":[{"id":"wamid.A","status":"failed","timestamp":"1689380458","recipient_id":"15551234567","errors":[{"code":131014,"title":"text"}]}]}`))
		if notices := failed.GetWhatsapp().GetNotices(); len(notices) != 1 || notices[0].GetEventId() != "wamid.A:failed" ||
			notices[0].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED || notices[0].GetDestination() != "+15551234567" ||
			notices[0].GetCode() != "131014" || notices[0].GetFailureKind() != v1.FailureKind_FAILURE_KIND_AMBIGUOUS {
			t.Errorf("unexpected notices %v", notices)
		}
		reply := read(change("messages", `{"messaging_product":"whatsapp","metadata":{"display_phone_number":"15550000000","phone_number_id":"106540352242922"},`+
			`"contacts":[{"profile":{"name":"Ann"},"wa_id":"12025550101"}],"messages":[{"context":{"from":"15550000000","id":"wamid.OUT"},`+
			`"from":"12025550101","id":"wamid.IN","timestamp":"1700000000","type":"button","button":{"text":"No","payload":"No-Button-Payload"}}]}`))
		if updates := reply.GetWhatsapp().GetUpdates(); len(updates) != 1 || updates[0].GetPhone() != "+12025550101" ||
			updates[0].GetBusinessPhoneNumberId() != "106540352242922" ||
			updates[0].GetButton().GetPayload() != "No-Button-Payload" || updates[0].GetButton().GetMessageId() != "wamid.OUT" {
			t.Errorf("unexpected updates %v", updates)
		}
		stop := read(change("user_preferences", `{"user_preferences":[{"wa_id":"16505551234","category":"marketing_messages","value":"stop","timestamp":1731705721}]}`))
		if updates := stop.GetWhatsapp().GetUpdates(); len(updates) != 1 ||
			updates[0].GetMarketing() != v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP {
			t.Errorf("unexpected updates %v", updates)
		}
		if other := read(`{"id":"1","event":"history","data":{}}`); other.GetResult() != nil {
			t.Errorf("unexpected facts %v", other)
		}
	})
}

func TestChecksTheConnection(t *testing.T) {
	health := func(can, display string) string {
		return fmt.Sprintf(`{"health_status":{"can_send_message":%q,"entities":[{"entity_type":"PHONE_NUMBER","id":%q,"can_send_message":%q}]},"display_phone_number":%q,"id":%q}`,
			can, numberID, can, display, numberID)
	}
	const shown = "+1 202-555-0100"
	const (
		available   = v1.CheckState_CHECK_STATE_AVAILABLE
		unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
		unknown     = v1.CheckState_CHECK_STATE_UNKNOWN
	)
	for name, tc := range map[string]struct {
		status  int
		body    string
		access  v1.CheckState
		issue   v1.CheckIssue
		feature v1.CheckState
	}{
		"available":      {200, health("AVAILABLE", shown), available, 0, available},
		"limited":        {200, health("LIMITED", shown), available, 0, available},
		"blocked":        {200, health("BLOCKED", shown), available, 0, unavailable},
		"no display":     {200, health("AVAILABLE", ""), available, 0, available},
		"another number": {200, health("AVAILABLE", "+1 202-555-0199"), unavailable, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0},
		"bad key":        {401, `{"error":"Invalid api token."}`, unavailable, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0},
		"forbidden":      {403, `{"error":"The endpoint is blocked"}`, unavailable, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, 0},
		"throttled":      {429, ``, unknown, v1.CheckIssue_CHECK_ISSUE_THROTTLED, 0},
		"outage":         {502, `<html>`, unknown, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, 0},
		"no id":          {200, `{}`, unknown, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/health_status" || r.URL.RawQuery != "fields=display_phone_number" || r.Header.Get("D360-API-KEY") != key {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				answer(tc.status, tc.body)(w, r)
			}, func(t *testing.T, executor integrations.Executor) {
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "360dialog", SettingsVersion: 1, Credentials: credentials,
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue() != tc.issue {
					t.Fatalf("want %v/%v, got %v, %v", tc.access, tc.issue, report, err)
				}
				if tc.access == available && (report.GetAccountId() != numberID || len(report.GetFeatures()) != 1 ||
					report.GetFeatures()[0].GetAvailability() != tc.feature) {
					t.Fatalf("want account %s with send %v, got %v", numberID, tc.feature, report)
				}
			})
		})
	}
}
