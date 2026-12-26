package infobip_test

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func whatsAppRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		ProviderId: "infobip", SettingsVersion: 1, Credentials: map[string]string{"baseUrl": baseURL, "apiKey": apiKey},
		Settings: map[string]string{"from": "+12025550102"}, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{Name: "order_update", Language: "en_GB"},
	}
}

func TestSendWhatsApp(t *testing.T) {
	full := whatsAppRequest()
	full.Template.BodyParameters = []*v1.WhatsAppParameter{{Text: "Ann"}}
	full.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "A-1"}}
	full.Template.UrlButtons = []*v1.WhatsAppURLButton{{Index: 2, Suffix: "second"}, {Index: 1, Suffix: "first"}}
	media := func(kind v1.WhatsAppMediaKind, link string) *v1.SendWhatsAppRequest {
		req := whatsAppRequest()
		req.Template.Header = &v1.WhatsAppTemplate_HeaderMedia{HeaderMedia: &v1.WhatsAppMedia{Kind: kind, Link: link}}
		return req
	}
	named := whatsAppRequest()
	named.Template.BodyParameters = []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}}
	named.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}}
	const body = `"body":{"type":"POSITIONAL_PARAMETERS","placeholders":[]}`
	for _, tc := range []struct {
		name string
		req  *v1.SendWhatsAppRequest
		data string
	}{
		{"no parameters", whatsAppRequest(), `{` + body + `}`},
		{"text header and buttons", full, `{"body":{"type":"POSITIONAL_PARAMETERS","placeholders":["Ann"]},` +
			`"header":{"type":"TEXT","placeholder":"A-1"},` +
			`"buttons":[{"type":"URL","parameter":"first"},{"type":"URL","parameter":"second"}]}`},
		{"named parameters", named, `{"body":{"type":"NAMED_PARAMETERS","namedParameters":[{"parameterName":"first_name","text":"Ann"}]},` +
			`"header":{"type":"TEXT_NAMED_PARAMETERS","parameterName":"shop","text":"Acme"}}`},
		{"image", media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE, "https://example.com/a.png"),
			`{` + body + `,"header":{"type":"IMAGE","mediaUrl":"https://example.com/a.png"}}`},
		{"video", media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO, "https://example.com/a.mp4"),
			`{` + body + `,"header":{"type":"VIDEO","mediaUrl":"https://example.com/a.mp4"}}`},
		{"document", media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT, "https://example.com/files/a.pdf?v=1"),
			`{` + body + `,"header":{"type":"DOCUMENT","mediaUrl":"https://example.com/files/a.pdf?v=1","filename":"a.pdf"}}`},
		{"unnamed document", media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT, "https://example.com/"),
			`{` + body + `,"header":{"type":"DOCUMENT","mediaUrl":"https://example.com/","filename":"document.pdf"}}`},
	} {
		var want map[string]any
		if err := json.Unmarshal([]byte(`{"messages":[{"from":"12025550102","to":"12025550101","content":`+
			`{"templateName":"order_update","language":"en_GB","templateData":`+tc.data+`}}]}`), &want); err != nil {
			t.Fatal(err)
		}
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || r.Host != baseURL ||
				r.URL.Path != "/whatsapp/1/message/template" || r.Header.Get("Authorization") != "App "+apiKey ||
				!reflect.DeepEqual(got, want) {
				t.Errorf("unexpected send: %s %s%s %v", r.Method, r.Host, r.URL.Path, got)
			}
			_, _ = io.WriteString(w, `{"messages":[{"to":"12025550101","messageCount":1,"messageId":"`+message+`",`+
				`"status":{"groupId":1,"groupName":"PENDING","id":7,"name":"PENDING_ENROUTE"}}]}`)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), tc.req)
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestSendWhatsAppRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	rejected := func(id, name string) string {
		return `{"messages":[{"messageId":"` + message + `","status":{"groupName":"REJECTED","id":` + id + `,"name":"` + name + `"}}]}`
	}
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		outcome    v1.SendOutcome
		kind       v1.FailureKind
		diagnostic v1.Diagnostic
		code       int32
	}{
		{"no credit", 200, rejected("12", "REJECTED_NOT_ENOUGH_CREDITS"), refused,
			v1.FailureKind_FAILURE_KIND_QUOTA, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, 12},
		{"destination", 200, rejected("52", "REJECTED_DESTINATION"), refused,
			v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, 52},
		{"flooding filter", 200, rejected("20", "REJECTED_FLOODING_FILTER"), refused,
			v1.FailureKind_FAILURE_KIND_DESTINATION, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, 20},
		{"unknown status", 200, rejected("999", "REJECTED_SOMETHING_NEW"), refused,
			v1.FailureKind_FAILURE_KIND_UNSPECIFIED, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 999},
		{"invalid request", 400, `{"requestError":{"serviceException":{"messageId":"BAD_REQUEST","text":"Bad request"}}}`, refused,
			v1.FailureKind_FAILURE_KIND_VALIDATION, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 0},
		{"refused key", 401, `{}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, 0},
		{"missing scope", 403, `{}`, refused, v1.FailureKind_FAILURE_KIND_PERMISSION, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, 0},
		{"throttled", 429, `{}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, v1.Diagnostic_DIAGNOSTIC_THROTTLED, 0},
		{"server failure", 500, `{}`, unconfirmed,
			v1.FailureKind_FAILURE_KIND_AMBIGUOUS, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, 0},
		{"malformed acceptance", 200, `{"messages":`, unconfirmed,
			v1.FailureKind_FAILURE_KIND_AMBIGUOUS, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, 0},
		{"redirect", 307, ``, unconfirmed,
			v1.FailureKind_FAILURE_KIND_AMBIGUOUS, v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), whatsAppRequest())
				if err != nil || response.GetOutcome() != tc.outcome || response.GetFailureKind() != tc.kind ||
					response.GetDiagnostic() != tc.diagnostic || response.GetErrorCode() != tc.code {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestSendWhatsAppBadSettings(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, change := range map[string]func(*v1.SendWhatsAppRequest){
			"base URL":            func(r *v1.SendWhatsAppRequest) { r.Credentials["baseUrl"] = "example.com" },
			"no key":              func(r *v1.SendWhatsAppRequest) { r.Credentials["apiKey"] = "" },
			"no sender":           func(r *v1.SendWhatsAppRequest) { r.Settings = nil },
			"alphanumeric sender": func(r *v1.SendWhatsAppRequest) { r.Settings["from"] = "Example" },
		} {
			t.Run(name+" "+mode, func(t *testing.T) {
				req := whatsAppRequest()
				change(req)
				response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), req)
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
					response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

// The payloads follow the webhooks of https://api.infobip.com/platform/1/openapi/whatsapp.
func whatsAppReport(group, name, errorName, errorID string) string {
	return `{"messageId":"` + message + `","to":"41793026731","status":{"groupName":"` + group + `","name":"` + name + `"},` +
		`"error":{"id":` + errorID + `,"name":"` + errorName + `"},"contact":{"phoneNumber":"41793026731","userId":"US.1349120865530274191"}}`
}

func whatsAppCallback(body string) *v1.VerifyCallbackRequest {
	req := signed(body)
	req.Use = v1.Capability_CAPABILITY_WHATSAPP_SEND
	return req
}

func TestWhatsAppCallbacks(t *testing.T) {
	const (
		userID = "US.1349120865530274191"
		seen   = `{"results":[{"messageId":"` + message + `","from":"385919998888","to":"41793026731",` +
			`"sentAt":"2018-12-12T11:21:57.793+0000","seenAt":"2018-12-12T11:21:58.251+0000","contact":{"userId":"` + userID + `"}}]}`
		text = `{"results":[{"from":"385919998888","to":"41793026731","integrationType":"WHATSAPP",` +
			`"receivedAt":"2025-01-01T10:10:00.000+0000","messageId":"wamid.HBgL=","message":{"text":"STOP","type":"TEXT"},` +
			`"contact":{"name":"Frank","phoneNumber":"385919998888","userId":"HR.123123123"}}],"messageCount":1,"pendingMessageCount":0}`
		// A person with a username can be known by the business-scoped id alone.
		button = `{"results":[{"from":"` + userID + `","to":"41793026731","messageId":"wamid.button=",` +
			`"message":{"type":"BUTTON","text":"Yes","payload":"yes-payload","context":{"id":"` + message + `","from":"41793026731"}},` +
			`"contact":{"userId":"` + userID + `"}}]}`
	)
	marketing := func(from, status string) string {
		return `{"from":"41793026731","content":{"sender":"41793026731","from":"` + from + `","notificationMessagesStatus":"` + status +
			`","description":"User requested to stop marketing messages"},"createdAt":"2024-01-01T01:00:00.000+0000"}`
	}
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		read := func(t *testing.T, body string) *v1.WhatsAppEvents {
			t.Helper()
			return verify(t, whatsAppCallback(body), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED).GetWhatsapp()
		}
		t.Run("delivery reports "+mode, func(t *testing.T) {
			undelivered := v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
			want := []struct {
				errorName string
				kind      v1.FailureKind
			}{
				{"EC_MARKETING_OPT_OUT", v1.FailureKind_FAILURE_KIND_OPTED_OUT},
				{"EC_FREQUENCY_CAPPING", v1.FailureKind_FAILURE_KIND_THROTTLED},
				{"EC_TEMPLATE_NOT_AVAILABLE", v1.FailureKind_FAILURE_KIND_CONTENT},
				{"EC_TEMPLATE_BLOCKED_BY_USER", v1.FailureKind_FAILURE_KIND_DESTINATION},
				{"EC_UNAUTHORIZED_ACCESS", v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
				{"EC_SENDER_NOT_REGISTERED", v1.FailureKind_FAILURE_KIND_PERMISSION},
				{"EC_PROVIDER_BILLING_ERROR", v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
			}
			body := `{"results":[` + whatsAppReport("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", "0")
			for _, tc := range want {
				body += `,` + whatsAppReport("REJECTED", "REJECTED", tc.errorName, "7000")
			}
			body += `,` + whatsAppReport("PENDING", "PENDING_ENROUTE", "NO_ERROR", "0") + `]}`
			response := verify(t, whatsAppCallback(body), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
			notices := response.GetWhatsapp().GetNotices()
			if response.GetSms() != nil || len(notices) != len(want)+1 {
				t.Fatalf("unexpected response: %v", response)
			}
			if first := notices[0]; first.GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED ||
				first.GetEventId() != message+"/DELIVERED_TO_HANDSET" || first.GetDestination() != "+41793026731" {
				t.Fatalf("unexpected notice: %v", first)
			}
			for i, tc := range want {
				if notice := notices[i+1]; notice.GetStatus() != undelivered || notice.GetFailureKind() != tc.kind || notice.GetCode() != "7000" {
					t.Errorf("%s: %v", tc.errorName, notice)
				}
			}
		})
		// A delivery report names no Channel, so the use of the address decides.
		t.Run("use "+mode, func(t *testing.T) {
			body := `{"results":[` + whatsAppReport("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", "0") + `]}`
			for _, use := range []v1.Capability{v1.Capability_CAPABILITY_UNSPECIFIED, v1.Capability_CAPABILITY_SMS_SEND} {
				req := signed(body)
				req.Use = use
				response := verify(t, req, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
				if response.GetWhatsapp() != nil || len(response.GetSms().GetNotices()) != 1 {
					t.Fatalf("%v: %v", use, response)
				}
			}
		})
		t.Run("seen "+mode, func(t *testing.T) {
			notices := read(t, seen).GetNotices()
			if len(notices) != 1 || notices[0].GetStatus() != v1.DeliveryStatus_DELIVERY_STATUS_READ ||
				notices[0].GetMessageId() != message || notices[0].GetEventId() != message+"/SEEN" ||
				notices[0].GetDestination() != "+385919998888" {
				t.Fatalf("unexpected notices: %v", notices)
			}
		})
		t.Run("inbound text "+mode, func(t *testing.T) {
			updates := read(t, text).GetUpdates()
			if len(updates) != 1 || updates[0].GetText() != "STOP" || updates[0].GetPhone() != "+385919998888" ||
				updates[0].GetUserId() != "HR.123123123" || updates[0].GetEventId() != "wamid.HBgL=" ||
				!updates[0].GetOccurredAt().AsTime().Equal(time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)) {
				t.Fatalf("unexpected updates: %v", updates)
			}
		})
		t.Run("quick reply "+mode, func(t *testing.T) {
			updates := read(t, button).GetUpdates()
			if len(updates) != 1 || updates[0].GetPhone() != "" || updates[0].GetUserId() != userID ||
				updates[0].GetButton().GetPayload() != "yes-payload" || updates[0].GetButton().GetText() != "Yes" ||
				updates[0].GetButton().GetMessageId() != message {
				t.Fatalf("unexpected updates: %v", updates)
			}
		})
		t.Run("marketing "+mode, func(t *testing.T) {
			stop := read(t, marketing("385919998888", "stop")).GetUpdates()
			if len(stop) != 1 || stop[0].GetMarketing() != v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP ||
				stop[0].GetPhone() != "+385919998888" || stop[0].GetUserId() != "" || stop[0].GetOccurredAt() == nil {
				t.Fatalf("unexpected updates: %v", stop)
			}
			if again := read(t, marketing("385919998888", "stop")).GetUpdates(); again[0].GetEventId() != stop[0].GetEventId() {
				t.Fatalf("unstable event: %v", again)
			}
			resume := read(t, marketing(userID, "resume")).GetUpdates()
			if len(resume) != 1 || resume[0].GetMarketing() != v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME ||
				resume[0].GetPhone() != "" || resume[0].GetUserId() != userID || resume[0].GetEventId() == stop[0].GetEventId() {
				t.Fatalf("unexpected updates: %v", resume)
			}
		})
		t.Run("ignored "+mode, func(t *testing.T) {
			for _, body := range []string{
				`{}`, `{"results":[]}`, `{"results":[{}]}`, marketing("385919998888", "something"),
				`{"results":[{"from":"385919998888","messageId":"1","message":{"type":"IMAGE"}}]}`,
				`{"results":[{"from":"Example","messageId":"1","message":{"type":"TEXT","text":"Hello"}}]}`,
			} {
				if events := read(t, body); events != nil {
					t.Errorf("%s: %v", body, events)
				}
			}
		})
		t.Run("refused "+mode, func(t *testing.T) {
			verify(t, whatsAppCallback(`{"results":`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
			verify(t, whatsAppCallback(marketing("Example", "stop")), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
			forged := callback(text, "00")
			forged.Use = v1.Capability_CAPABILITY_WHATSAPP_SEND
			verify(t, forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
		})
	}
}

// Infobip's URL button takes a value and no name for it.
func TestSendWhatsAppRefusesANamedButtonParameterBeforeAnyCall(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) {
		t.Error("a refused request reached Infobip")
	}) {
		t.Run(mode, func(t *testing.T) {
			request := whatsAppRequest()
			request.Template.UrlButtons = []*v1.WhatsAppURLButton{{Suffix: "ann", ParameterName: "code"}}
			response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), request)
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE ||
				response.GetFailureKind() != v1.FailureKind_FAILURE_KIND_VALIDATION {
				t.Fatalf("want a refusal, got %v, %v", response, err)
			}
		})
	}
}
