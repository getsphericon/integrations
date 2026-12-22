package meta_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/getsphericon/integrations/providers/meta"
)

const (
	token     = "secret-access-token"
	appSecret = "secret-app-secret"
	verify    = "secret-verify-token"
	numberID  = "104000000000001"
)

var credentials = map[string]string{
	"accessToken": token, "appSecret": appSecret, "verifyToken": verify, "phoneNumberId": numberID,
}

// each runs a case embedded and through the gRPC executor against one fixture.
func each(t *testing.T, handler http.Handler, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	registry := integrations.NewRegistry()
	if err := registry.Register(meta.New(fixture.Client(), fixture.URL+"/v23.0")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func sendRequest(category v1.WhatsAppTemplateCategory) *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		ProviderId: "meta", SettingsVersion: 1, Credentials: credentials, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{
			Name: "spring_sale", Language: "en_US", Category: category,
			BodyParameters: []string{"Ann", "20%"},
			Header: &v1.WhatsAppTemplate_HeaderMedia{HeaderMedia: &v1.WhatsAppMedia{
				Kind: v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE, Link: "https://example.com/sale.png",
			}},
			UrlButtons: []*v1.WhatsAppURLButton{{Index: 1, Suffix: "ann"}},
		},
	}
}

const wantMarketing = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"+12025550101","type":"template",` +
	`"template":{"name":"spring_sale","language":{"code":"en_US"},"components":[` +
	`{"type":"header","parameters":[{"type":"image","image":{"link":"https://example.com/sale.png"}}]},` +
	`{"type":"body","parameters":[{"type":"text","text":"Ann"},{"type":"text","text":"20%"}]},` +
	`{"type":"button","sub_type":"url","index":"1","parameters":[{"type":"text","text":"ann"}]}]}}`

func TestSendsTemplatesToTheRightEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		category v1.WhatsAppTemplateCategory
		path     string
	}{
		"marketing": {v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_MARKETING, "/v23.0/" + numberID + "/marketing_messages"},
		"utility":   {v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY, "/v23.0/" + numberID + "/messages"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.Path != tc.path || r.Header.Get("Authorization") != "Bearer "+token ||
					r.Header.Get("Content-Type") != "application/json" || string(body) != wantMarketing {
					t.Errorf("unexpected request %s %s %s", r.Method, r.URL.Path, body)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
				if _, err := fmt.Fprint(w, `{"messaging_product":"whatsapp","contacts":[{"input":"12025550101","wa_id":"12025550101"}],"messages":[{"id":"wamid.ACCEPTED"}]}`); err != nil {
					t.Errorf("write response: %v", err)
				}
			}), func(t *testing.T, executor integrations.Executor) {
				response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), sendRequest(tc.category))
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != "wamid.ACCEPTED" {
					t.Fatalf("want acceptance, got %v, %v", response, err)
				}
			})
		})
	}
}

func TestSendsTextHeaderAndOmitsEmptyComponents(t *testing.T) {
	const want = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"+12025550101","type":"template",` +
		`"template":{"name":"hello","language":{"code":"en"},"components":[{"type":"header","parameters":[{"type":"text","text":"Hi"}]}]}}`
	each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != want {
			t.Errorf("unexpected body %s", body)
		}
		if _, err := fmt.Fprint(w, `{"messages":[{"id":"wamid.X"}]}`); err != nil {
			t.Errorf("write response: %v", err)
		}
	}), func(t *testing.T, executor integrations.Executor) {
		request := &v1.SendWhatsAppRequest{
			ProviderId: "meta", SettingsVersion: 1, Credentials: credentials, To: "+12025550101",
			Template: &v1.WhatsAppTemplate{
				Name: "hello", Language: "en", Category: v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY,
				Header: &v1.WhatsAppTemplate_HeaderText{HeaderText: "Hi"},
			},
		}
		response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), request)
		if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("want acceptance, got %v, %v", response, err)
		}
	})
}

func TestSendClassifiesProviderErrors(t *testing.T) {
	type want struct {
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}
	refused := v1.SendOutcome_SEND_OUTCOME_REFUSED
	for name, tc := range map[string]struct {
		status int
		body   string
		code   int32
		want   want
	}{
		"expired token":        {400, `{"error":{"code":190}}`, 190, want{refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION}},
		"permission":           {403, `{"error":{"code":200}}`, 200, want{refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION}},
		"not allowed":          {400, `{"error":{"code":131031}}`, 131031, want{refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION}},
		"rate limit":           {429, `{"error":{"code":130429}}`, 130429, want{refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED}},
		"pair rate limit":      {400, `{"error":{"code":131056}}`, 131056, want{refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED}},
		"recipient limited":    {400, `{"error":{"code":131049}}`, 131049, want{refused, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED}},
		"marketing stopped":    {400, `{"error":{"code":131050}}`, 131050, want{refused, v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT}},
		"unreachable":          {400, `{"error":{"code":131026}}`, 131026, want{refused, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION}},
		"blocked":              {400, `{"error":{"code":130403}}`, 130403, want{refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_DESTINATION}},
		"template missing":     {400, `{"error":{"code":132001}}`, 132001, want{refused, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"template paused":      {400, `{"error":{"code":132015}}`, 132015, want{refused, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"template disabled":    {400, `{"error":{"code":132016}}`, 132016, want{refused, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"template not allowed": {400, `{"error":{"code":134102}}`, 134102, want{refused, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"parameter mismatch":   {400, `{"error":{"code":132000}}`, 132000, want{refused, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"invalid parameter":    {400, `{"error":{"code":100}}`, 100, want{refused, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT}},
		"unknown 4xx":          {400, `{"error":{"code":999999}}`, 999999, want{refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
		"unauthorized no body": {401, `nope`, 0, want{refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION}},
		"server error":         {503, `{"error":{"code":2}}`, 0, want{v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS, v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
		"garbled acceptance":   {200, `{`, 0, want{v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
		"no message id":        {200, `{"messages":[]}`, 0, want{v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, v1.FailureKind_FAILURE_KIND_AMBIGUOUS}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprint(w, strings.Replace(tc.body, `{"code"`, `{"message":"leaks `+token+` and the recipient","code"`, 1)); err != nil {
					t.Errorf("write response: %v", err)
				}
			}), func(t *testing.T, executor integrations.Executor) {
				response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(),
					sendRequest(v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY))
				got := want{response.GetOutcome(), response.GetDiagnostic(), response.GetFailureKind()}
				if err != nil || got != tc.want || response.GetErrorCode() != tc.code || response.GetMessageId() != "" {
					t.Fatalf("want %+v with code %d, got %v, %v", tc.want, tc.code, response, err)
				}
				if strings.Contains(fmt.Sprint(response, err), token) || strings.Contains(response.String(), "leaks") {
					t.Fatal("the provider's text reached the response")
				}
			})
		})
	}
}

func TestSendLeavesAcceptanceUnknownOnTransportFailure(t *testing.T) {
	var calls atomic.Int32
	each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		hijack, _, _ := w.(http.Hijacker).Hijack()
		_ = hijack.Close()
	}), func(t *testing.T, executor integrations.Executor) {
		calls.Store(0)
		response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(),
			sendRequest(v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY))
		if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED ||
			response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT || calls.Load() != 1 {
			t.Fatalf("want unknown acceptance after one call, got %v, %v, %d calls", response, err, calls.Load())
		}
	})
}

func TestSendRefusesInvalidRequestsBeforeAnyCall(t *testing.T) {
	var calls atomic.Int32
	each(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), func(t *testing.T, executor integrations.Executor) {
		calls.Store(0)
		utility := v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY
		for name, mutate := range map[string]func(*v1.SendWhatsAppRequest){
			"bad phone":       func(r *v1.SendWhatsAppRequest) { r.To = "12025550101" },
			"short phone":     func(r *v1.SendWhatsAppRequest) { r.To = "+1202" },
			"no template":     func(r *v1.SendWhatsAppRequest) { r.Template = nil },
			"no name":         func(r *v1.SendWhatsAppRequest) { r.Template.Name = "" },
			"no language":     func(r *v1.SendWhatsAppRequest) { r.Template.Language = "" },
			"no category":     func(r *v1.SendWhatsAppRequest) { r.Template.Category = 0 },
			"http media":      func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Link = "http://example.com/a.png" },
			"no media kind":   func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Kind = 0 },
			"no provider":     func(r *v1.SendWhatsAppRequest) { r.ProviderId = "" },
			"no version":      func(r *v1.SendWhatsAppRequest) { r.SettingsVersion = 0 },
			"non-UTF-8 value": func(r *v1.SendWhatsAppRequest) { r.Template.BodyParameters = []string{"\xff"} },
		} {
			request := sendRequest(utility)
			mutate(request)
			response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), request)
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED {
				t.Errorf("%s: want refusal, got %v, %v", name, response, err)
			}
			wantDiagnostic := v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST
			if name == "non-UTF-8 value" {
				wantDiagnostic = v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8
			}
			if response.GetDiagnostic() != wantDiagnostic || response.GetFailureKind() != v1.FailureKind_FAILURE_KIND_VALIDATION {
				t.Errorf("%s: unexpected refusal %v", name, response)
			}
		}
		incomplete := sendRequest(utility)
		incomplete.Credentials = map[string]string{"accessToken": token}
		response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), incomplete)
		if err != nil || response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
			t.Errorf("want invalid settings, got %v, %v", response, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("a refused request reached the provider %d times", calls.Load())
		}
	})
}

func callbackRequest(method, rawURL string, body []byte, signature string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{
		ProviderId: "meta", SettingsVersion: 1, Credentials: credentials, Url: rawURL, Method: method, Body: body,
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

func TestChecksTheConnection(t *testing.T) {
	for name, tc := range map[string]struct {
		status       int
		body         string
		access       v1.CheckState
		issue        v1.CheckIssue
		availability v1.CheckState
	}{
		"connected":     {200, `{"status":"CONNECTED","id":"1"}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0, v1.CheckState_CHECK_STATE_AVAILABLE},
		"not connected": {200, `{"status":"PENDING","id":"1"}`, v1.CheckState_CHECK_STATE_AVAILABLE, 0, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"bad token":     {400, `{"error":{"code":190}}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 0},
		"no permission": {403, `{"error":{"code":10}}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, 0},
		"unknown id":    {400, `{"error":{"code":100}}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 0},
		"outage":        {502, `<html>`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v23.0/"+numberID || r.URL.Query().Get("fields") != "status" ||
					r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				if _, err := fmt.Fprint(w, tc.body); err != nil {
					t.Errorf("write response: %v", err)
				}
			}), func(t *testing.T, executor integrations.Executor) {
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "meta", SettingsVersion: 1, Credentials: credentials,
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue() != tc.issue {
					t.Fatalf("want %v/%v, got %v, %v", tc.access, tc.issue, report, err)
				}
				if tc.availability != 0 {
					features := report.GetFeatures()
					if len(features) != 1 || features[0].GetCapability() != v1.Capability_CAPABILITY_WHATSAPP_SEND || features[0].GetAvailability() != tc.availability {
						t.Fatalf("want WhatsApp send %v, got %v", tc.availability, features)
					}
				}
			})
		})
	}
}

func TestManifestDeclaresTheChannel(t *testing.T) {
	manifest := meta.New(nil, "").Manifest()
	var schema struct {
		Properties map[string]struct {
			WriteOnly bool `json:"writeOnly"`
			Callback  bool `json:"x-callback"`
		}
	}
	if err := json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &schema); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"accessToken", "appSecret", "verifyToken"} {
		if !schema.Properties[field].WriteOnly {
			t.Errorf("%s must be write-only", field)
		}
	}
	if !schema.Properties["appSecret"].Callback || !schema.Properties["verifyToken"].Callback || schema.Properties["accessToken"].Callback {
		t.Error("only the webhook secrets are callback credentials")
	}
	if len(manifest.GetRequiredCapabilities()) != 1 || manifest.GetRequiredCapabilities()[0] != v1.Capability_CAPABILITY_WHATSAPP_SEND {
		t.Errorf("unexpected required capabilities %v", manifest.GetRequiredCapabilities())
	}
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
