package meta_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/meta"
)

const marketingPath = "/v27.0/" + numberID + "/marketing_messages"

const wantMarketing = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"+12025550101","type":"template",` +
	`"template":{"name":"spring_sale","language":{"code":"en_US"},"components":[` +
	`{"type":"header","parameters":[{"type":"image","image":{"link":"https://example.com/sale.png"}}]},` +
	`{"type":"body","parameters":[{"type":"text","text":"Ann"},{"type":"text","text":"20%"}]},` +
	`{"type":"button","sub_type":"url","index":"1","parameters":[{"type":"text","text":"ann"}]}]}}`

func sendRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		Account: &v1.Account{ProviderId: "meta", SettingsVersion: 2, Access: integrations.ByCredentials(credentials)}, Settings: settings, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{
			Name: "spring_sale", Language: "en_US", BodyParameters: []*v1.WhatsAppParameter{{Text: "Ann"}, {Text: "20%"}},
			Header: &v1.WhatsAppTemplate_HeaderMedia{HeaderMedia: &v1.WhatsAppMedia{
				Kind: v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE, Link: "https://example.com/sale.png",
			}},
			UrlButtons: []*v1.WhatsAppURLButton{{Index: 1, Suffix: "ann"}},
		},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	t.Helper()
	return executor.SendWhatsApp(t.Context(), request)
}

// answer writes a fixture's reply.
func answer(t *testing.T, w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	if _, err := fmt.Fprint(w, body); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func TestSendsAMarketingTemplateToTheMarketingEndpoint(t *testing.T) {
	each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != marketingPath || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("Content-Type") != "application/json" || string(body) != wantMarketing {
			t.Errorf("unexpected request %s %s %s", r.Method, r.URL.Path, body)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answer(t, w, http.StatusOK, `{"messaging_product":"whatsapp","contacts":[{"input":"12025550101","wa_id":"12025550101"}],"messages":[{"id":"wamid.ACCEPTED"}]}`)
	}), func(t *testing.T, executor integrations.Executor) {
		response, err := send(t, executor, sendRequest())
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != "wamid.ACCEPTED" {
			t.Fatalf("want acceptance, got %v, %v", response, err)
		}
	})
}

func TestSendsTextHeaderAndOmitsEmptyComponents(t *testing.T) {
	const want = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"+12025550101","type":"template",` +
		`"template":{"name":"hello","language":{"code":"en"},"components":[{"type":"header","parameters":[{"type":"text","text":"Hi"}]}]}}`
	each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != want {
			t.Errorf("unexpected body %s", body)
		}
		answer(t, w, http.StatusOK, `{"messages":[{"id":"wamid.X"}]}`)
	}), func(t *testing.T, executor integrations.Executor) {
		request := sendRequest()
		request.Template = &v1.WhatsAppTemplate{Name: "hello", Language: "en", Header: &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "Hi"}}}
		response, err := send(t, executor, request)
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("want acceptance, got %v, %v", response, err)
		}
	})
}

// A utility template is refused by the marketing endpoint and is never sent to /messages.
func TestSendNeverFallsBackToTheMessagesEndpoint(t *testing.T) {
	var calls atomic.Int32
	each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != marketingPath {
			t.Errorf("sent to %s", r.URL.Path)
		}
		answer(t, w, http.StatusBadRequest, `{"error":{"code":134100,"message":"Only marketing templates are supported"}}`)
	}), func(t *testing.T, executor integrations.Executor) {
		calls.Store(0)
		response, err := send(t, executor, sendRequest())
		if err != nil || response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE || calls.Load() != 1 {
			t.Fatalf("want an unavailable template after one call, got %v, %v, %d calls", response, err, calls.Load())
		}
	})
}

type verdict struct {
	diagnostic v1.Diagnostic
	kind       v1.FailureKind
}

func TestSendClassifiesMetasRefusals(t *testing.T) {
	var (
		unauthorized = verdict{v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION}
		forbidden    = verdict{v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION}
		sender       = verdict{v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION}
		template     = verdict{v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}
		throttled    = verdict{v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED}
		stopped      = verdict{v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT}
		withheld     = verdict{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED}
		recipient    = verdict{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION}
		invalid      = verdict{v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT}
	)
	for _, tc := range []struct {
		want  verdict
		codes []int32
	}{
		{unauthorized, []int32{0, 190}},
		{forbidden, []int32{3, 10, 200, 299}},
		{sender, []int32{131005, 131031, 368, 131042, 131037, 131045, 133006, 133010}},
		{template, []int32{132001, 132015, 132016, 134100, 134101, 134102}},
		{throttled, []int32{4, 80007, 130429, 131048, 131056, 131057}},
		{stopped, []int32{131050}},
		{withheld, []int32{131049, 131066, 130472}},
		{recipient, []int32{131026, 131021, 130403, 130497}},
		{invalid, []int32{100, 131008, 131009, 131047, 131053, 132000, 132005, 132012, 132018, 999999}},
	} {
		for _, code := range tc.codes {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					answer(t, w, http.StatusBadRequest, fmt.Sprintf(
						`{"error":{"message":"leaks %s","error_data":{"details":"leaks the recipient"},"code":%d}}`, token, code))
				}), func(t *testing.T, executor integrations.Executor) {
					response, err := send(t, executor, sendRequest())
					got := verdict{response.GetResult().GetDiagnostic(), response.GetResult().GetFailureKind()}
					if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED || got != tc.want ||
						response.GetResult().GetErrorCode() != code || response.GetMessageId() != "" {
						t.Fatalf("want %+v with code %d, got %v, %v", tc.want, code, response, err)
					}
					if strings.Contains(response.String(), "leaks") {
						t.Fatal("the provider's text reached the response")
					}
				})
			})
		}
	}
}

// A 429 says the request was not taken, whatever its body is.
func TestSendIsThrottledByABare429(t *testing.T) {
	each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answer(t, w, http.StatusTooManyRequests, `slow down`)
	}), func(t *testing.T, executor integrations.Executor) {
		response, err := send(t, executor, sendRequest())
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
			response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_THROTTLED || response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_THROTTLED {
			t.Fatalf("want a throttled refusal, got %v, %v", response, err)
		}
	})
}

func TestSendLeavesAcceptanceUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		body       string
		diagnostic v1.Diagnostic
	}{
		"server error":       {503, `{"error":{"code":2}}`, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"server error page":  {502, `<html>`, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"request timeout":    {408, `{"error":{"code":2}}`, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"not Meta's error":   {401, `nope`, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"redirect":           {307, ``, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"garbled acceptance": {200, `{`, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"no message id":      {200, `{"messages":[]}`, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				answer(t, w, tc.status, tc.body)
			}), func(t *testing.T, executor integrations.Executor) {
				response, err := send(t, executor, sendRequest())
				if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED ||
					response.GetResult().GetDiagnostic() != tc.diagnostic || response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_AMBIGUOUS {
					t.Fatalf("want unknown acceptance with %v, got %v, %v", tc.diagnostic, response, err)
				}
			})
		})
	}
}

func TestSendDoesNotReplayALostResponse(t *testing.T) {
	var calls atomic.Int32
	each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		hijack, _, _ := w.(http.Hijacker).Hijack()
		_ = hijack.Close()
	}), func(t *testing.T, executor integrations.Executor) {
		calls.Store(0)
		response, err := send(t, executor, sendRequest())
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED ||
			response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT || calls.Load() != 1 {
			t.Fatalf("want unknown acceptance after one call, got %v, %v, %d calls", response, err, calls.Load())
		}
	})
}

// A message that found no connection was not taken, so the caller may send it later.
func TestASendThatFoundNoConnectionIsRefused(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(meta.New(nil, closed.URL)); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		response, err := send(t, executor, sendRequest())
		if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
			response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE {
			t.Errorf("%s: unexpected result: %v, %v", mode, response, err)
		}
	}
}

func TestSendRefusesInvalidRequestsBeforeAnyCall(t *testing.T) {
	var calls atomic.Int32
	each(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), func(t *testing.T, executor integrations.Executor) {
		calls.Store(0)
		for name, tc := range map[string]struct {
			diagnostic v1.Diagnostic
			mutate     func(*v1.SendWhatsAppRequest)
		}{
			"bad phone":         {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.To = "12025550101" }},
			"short phone":       {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.To = "+1202" }},
			"no template":       {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template = nil }},
			"no name":           {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template.Name = "" }},
			"no language":       {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template.Language = "" }},
			"no provider":       {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Account.ProviderId = "" }},
			"no version":        {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Account.SettingsVersion = 0 }},
			"http media":        {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Link = "http://example.com/a.png" }},
			"no media kind":     {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Kind = 0 }},
			"named and unnamed": {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.SendWhatsAppRequest) { r.Template.BodyParameters[0].Name = "first_name" }},
			"not UTF-8":         {v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, func(r *v1.SendWhatsAppRequest) { r.Template.BodyParameters = []*v1.WhatsAppParameter{{Text: "\xff"}} }},
			"no token": {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.SendWhatsAppRequest) {
				r.Account.Access = integrations.ByCredentials(map[string]string{"appId": appID})
			}},
			"no number": {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.SendWhatsAppRequest) {
				r.Settings = map[string]string{"messagingAccountId": messagingAccountID}
			}},
			"number of the account": {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.SendWhatsAppRequest) {
				r.Account.Access = integrations.ByCredentials(map[string]string{"accessToken": token, "phoneNumberId": numberID})
				r.Settings = nil
			}},
			"number with a path": {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.SendWhatsAppRequest) {
				r.Settings = map[string]string{"phoneNumberId": "1/messages", "messagingAccountId": messagingAccountID}
			}},
		} {
			request := sendRequest()
			tc.mutate(request)
			response, err := send(t, executor, request)
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetResult().GetDiagnostic() != tc.diagnostic || response.GetResult().GetFailureKind() != v1.FailureKind_FAILURE_KIND_VALIDATION {
				t.Errorf("%s: want %v, got %v, %v", name, tc.diagnostic, response, err)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("a refused request reached the provider %d times", calls.Load())
		}
	})
}
