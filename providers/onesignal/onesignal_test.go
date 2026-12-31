package onesignal_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/onesignal"
)

const (
	appID   = "5eb5a37e-b458-11e3-ac11-000c2940e62c"
	apiKey  = "os_v2_app_example"
	token   = "example-webhook-token"
	message = "b98881cc-1e94-4366-bbd9-db8f3429292b"
	eventID = "7d4b3c2a-1f0e-4d9c-8b7a-6e5f4d3c2b1a"
)

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func registry(t *testing.T, handler http.HandlerFunc) *executor.Registry {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(onesignal.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in OneSignal's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func account() map[string]string {
	return map[string]string{"appId": appID, "apiKey": apiKey, "webhookToken": token}
}

func sendRequest() *v1.SendMobilePushRequest {
	return &v1.SendMobilePushRequest{
		Account: &v1.Account{ProviderId: "onesignal", SettingsVersion: 1, Access: integrations.ByCredentials(account())},
		To:      "customer-1", Title: "Title", Text: "Text",
	}
}

func send(t *testing.T, executor integrations.Executor, req *v1.SendMobilePushRequest) *v1.SendMobilePushResponse {
	t.Helper()
	response, err := executor.SendMobilePush(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestSendRequest(t *testing.T) {
	image := "https://example.com/a.png"
	base := func(more map[string]any) map[string]any {
		want := map[string]any{
			"app_id": appID, "target_channel": "push",
			"include_aliases": map[string]any{"external_id": []any{"customer-1"}},
			"isIos":           true, "isAndroid": true, "isHuawei": true, "isAdm": true,
			"headings": map[string]any{"en": "Title"}, "contents": map[string]any{"en": "Text"},
		}
		for name, value := range more {
			want[name] = value
		}
		return want
	}
	for _, tc := range []struct {
		name, title, text, link, image string
		want                           map[string]any
	}{
		{name: "plain", want: base(nil)},
		{name: "https link and image", link: "https://example.com/orders/1", image: image, want: base(map[string]any{
			"url": "https://example.com/orders/1", "big_picture": image, "ios_attachments": map[string]any{"id": image},
		})},
		{name: "deep link", link: "exampleapp://orders/1", want: base(map[string]any{"app_url": "exampleapp://orders/1"})},
		{
			name: "literal Liquid", title: "{{ first_name }}", text: "a {% endraw %} {{b}} {", link: "https://example.com/{{id}}",
			image: "https://example.com/{{x}}.png",
			want: base(map[string]any{
				"headings":        map[string]any{"en": `{{ "{" }}{{ "{" }} first_name }}`},
				"contents":        map[string]any{"en": `a {{ "{" }}% endraw %} {{ "{" }}{{ "{" }}b}} {{ "{" }}`},
				"url":             "https://example.com/%7B%7Bid%7D%7D",
				"big_picture":     "https://example.com/%7B%7Bx%7D%7D.png",
				"ios_attachments": map[string]any{"id": "https://example.com/%7B%7Bx%7D%7D.png"},
			}),
		},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || r.Host != "api.onesignal.com" ||
				r.URL.Path != "/notifications" || r.Header.Get("Authorization") != "Key "+apiKey || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("unexpected send: %s %s %v", r.Method, r.URL.Path, got)
			}
			_, _ = io.WriteString(w, `{"id":"`+message+`","external_id":null}`)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				req := sendRequest()
				req.Link, req.ImageUrl = tc.link, tc.image
				if tc.title != "" {
					req.Title, req.Text = tc.title, tc.text
				}
				response := send(t, executor, req)
				if response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
					t.Fatalf("unexpected result: %v", response)
				}
			})
		}
	}
}

func TestSendAnswers(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	accepted := v1.SendOutcome_SEND_OUTCOME_ACCEPTED
	destination, unclassified := v1.FailureKind_FAILURE_KIND_DESTINATION, v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	ambiguous := v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	unreachable := v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE
	other, unexpected := v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
	invalid := v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		outcome    v1.SendOutcome
		kind       v1.FailureKind
		diagnostic v1.Diagnostic
		retry      int64
	}{
		{"not subscribed", 200, `{"id":"","errors":["All included players are not subscribed"]}`, refused, destination, unreachable, 0},
		{"invalid alias", 200, `{"id":"","errors":{"invalid_aliases":{"external_id":["customer-1"]}}}`, refused, destination, unreachable, 0},
		{"another reason", 200, `{"id":"","errors":["Sending disabled"]}`, refused, unclassified, other, 0},
		{"empty id alone", 200, `{"id":""}`, refused, unclassified, other, 0},
		{"some aliases invalid", 200, `{"id":"` + message + `","errors":{"invalid_aliases":{"external_id":["customer-1"]}}}`, accepted, 0, 0, 0},
		{"malformed request", 400, `{"errors":["Message Notifications must have English language content"]}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, other, 30},
		{"refused key", 401, `{"errors":["Access denied."]}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, 30},
		{"not on the plan", 403, `{"errors":["This API is not available for applications on your plan."]}`, refused, v1.FailureKind_FAILURE_KIND_PERMISSION, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, 30},
		{"unknown app", 404, `{}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, other, 30},
		{"throttled", 429, `{"errors":["API rate limit exceeded"]}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, v1.Diagnostic_DIAGNOSTIC_THROTTLED, 30},
		{"unknown status", 418, `<html>`, refused, unclassified, other, 30},
		{"conflict", 409, `{}`, unconfirmed, ambiguous, unexpected, 0},
		{"server failure", 503, `{}`, unconfirmed, ambiguous, unexpected, 0},
		{"no id", 200, `{}`, unconfirmed, ambiguous, invalid, 0},
		{"malformed acceptance", 200, `{"id":`, unconfirmed, ambiguous, invalid, 0},
		{"redirect", 307, ``, unconfirmed, ambiguous, unexpected, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response := send(t, executor, sendRequest())
				if response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind ||
					response.GetResult().GetDiagnostic() != tc.diagnostic || response.GetResult().GetRetryAfter().GetSeconds() != tc.retry {
					t.Fatalf("unexpected result: %v", response)
				}
			})
		}
	}
}

func TestBadAccountIsRefusedWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, value := range map[string]string{"appId": "../apps", "apiKey": "key\nX: y"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				req := sendRequest()
				req.Account.GetCredentials().GetValues()[name] = value
				if response := send(t, executor, req); response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v", response)
				}
			})
		}
	}
}

// callback is an event as the prescribed template renders it.
func callback(kind, messageID string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: "onesignal", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"webhookToken": token})}, Url: "https://example.com/hooks/fixture", Method: http.MethodPost,
		Headers: []*v1.CallbackHeader{{Name: "authorization", Values: [][]byte{[]byte("Bearer " + token)}}},
		Body: []byte(`{"kind": "` + kind + `", "id": "` + eventID + `", "message_id": "` + messageID +
			`", "external_id": "customer-1"}`),
	}
}

func TestCallbacks(t *testing.T) {
	verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		t.Run("events "+mode, func(t *testing.T) {
			for _, tc := range []struct {
				kind   string
				status v1.DeliveryStatus
				reason v1.FailureKind
			}{
				{"message.push.received", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0},
				{"message.push.clicked", v1.DeliveryStatus_DELIVERY_STATUS_CLICKED, 0},
				{"message.push.failed", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0},
				{"message.push.unsubscribed", v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, v1.FailureKind_FAILURE_KIND_DESTINATION},
			} {
				notices := verify(t, callback(tc.kind, message), verified).GetNotices().GetNotices()
				if len(notices) != 1 || notices[0].GetEventId() != eventID || notices[0].GetMessageId() != message ||
					notices[0].GetDestination() != "customer-1" || notices[0].GetStatus() != tc.status || notices[0].GetFailureKind() != tc.reason {
					t.Fatalf("%s: unexpected notices: %v", tc.kind, notices)
				}
			}
			for _, req := range []*v1.VerifyCallbackRequest{
				callback("message.push.sent", message), callback("message.email.opened", message), callback("message.push.clicked", ""),
			} {
				if response := verify(t, req, verified); response.GetResult() != nil {
					t.Fatalf("nothing to act on: %v", response)
				}
			}
		})
		t.Run("rejections "+mode, func(t *testing.T) {
			forged := callback("message.push.received", message)
			forged.Headers[0].Values = [][]byte{[]byte("Bearer another-webhook-token")}
			verify(t, forged, unauthentic)
			bare := callback("message.push.received", message)
			bare.Headers = nil
			verify(t, bare, unauthentic)
			unset := callback("message.push.received", message)
			unset.Account.Access, unset.Headers[0].Values = integrations.ByCredentials(nil), [][]byte{[]byte("Bearer ")}
			verify(t, unset, unauthentic)
			for _, body := range []string{`{"kind":`, `{}`, `{"kind":"message.push.clicked","message_id":"` + message + `"}`} {
				req := callback("", "")
				req.Body = []byte(body)
				verify(t, req, malformed)
			}
			get := callback("message.push.received", message)
			get.Method = http.MethodGet
			verify(t, get, malformed)
		})
	}
}

func TestSetupPrescribesTheEventBody(t *testing.T) {
	sections := onesignal.New(nil).Manifest.GetSetupSections()
	_, template, _ := strings.Cut(sections[len(sections)-1].GetBody(), "\n")
	var fields map[string]string
	if err := json.Unmarshal([]byte(template), &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"kind": "{{ event.kind }}", "id": "{{ event.id }}", "message_id": "{{ message.id }}", "external_id": "{{ event.external_id }}",
	}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("template = %v", fields)
	}
}

func TestCheckConnection(t *testing.T) {
	app := `{"id":"` + appID + `","name":"Example","gcm_key":"secret"}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		access v1.CheckState
		issue  v1.IssueKind
	}{
		{"available", 200, app, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		{"refused key", 401, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{"unknown app", 404, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{"missing permission", 403, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{"throttled", 429, `{}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
		{"server failure", 500, `{}`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{"malformed", 200, `<html>`, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/apps/"+appID || r.URL.RawQuery != "view=config" ||
				r.Header.Get("Authorization") != "Key "+apiKey {
				t.Errorf("unexpected check: %s %s", r.Method, r.URL)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: "onesignal", SettingsVersion: 1, Access: integrations.ByCredentials(account())},
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
				if tc.access == v1.CheckState_CHECK_STATE_AVAILABLE && report.GetAccountId() != appID {
					t.Fatalf("account = %q", report.GetAccountId())
				}
			})
		}
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	saved := registry(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"`+message+`"}`)
	})
	integrationstest.SettingsVersions(t, saved, "onesignal",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			req := sendRequest()
			req.Account.SettingsVersion, req.Account.Access, req.Settings = version, integrations.ByCredentials(example.Account), example.Sender
			if response := send(t, executor, req); response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v", response)
			}
		})
}
