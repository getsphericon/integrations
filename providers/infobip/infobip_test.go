package infobip_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/infobip"
)

const (
	baseURL     = "example.api.infobip.com"
	apiKey      = "example-key"
	secret      = "example-secret"
	message     = "2250be2d4219-3af1-78856-aabe-1362af1edfd2"
	callbackURL = "https://example.com/hooks/fixture"
)

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func registry(t *testing.T, handler http.HandlerFunc) *integrations.Registry {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := integrations.NewRegistry()
	if err := registry.Register(infobip.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in Infobip's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func sendRequest(base string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		ProviderId: "infobip", SettingsVersion: 1, Credentials: map[string]string{"baseUrl": base, "apiKey": apiKey},
		Settings: map[string]string{"from": "+12025550102"}, To: "+12025550101", Body: "Example",
		DeliveryCallbackUrl: callbackURL,
	}
}

func TestSend(t *testing.T) {
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"messages":[{"sender":"12025550102","destinations":[{"to":"12025550101"}],`+
		`"content":{"text":"Example"},"webhooks":{"delivery":{"url":"`+callbackURL+`"},"contentType":"application/json"}}]}`), &want); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || r.Host != baseURL ||
			r.URL.Path != "/sms/3/messages" || r.Header.Get("Authorization") != "App "+apiKey || !reflect.DeepEqual(got, want) {
			t.Errorf("unexpected send: %s %s%s %v", r.Method, r.Host, r.URL.Path, got)
		}
		_, _ = io.WriteString(w, `{"bulkId":"BULK-ID-123-xyz","messages":[{"messageId":"`+message+`",`+
			`"status":{"groupId":1,"groupName":"PENDING","id":26,"name":"PENDING_ACCEPTED"},"destination":"12025550101"}]}`)
	}) {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), sendRequest(baseURL))
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
				t.Fatalf("unexpected result: %v, %v", response, err)
			}
		})
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	rejected := func(id, name string) string {
		return `{"messages":[{"messageId":"` + message + `","status":{"groupName":"REJECTED","id":` + id + `,"name":"` + name + `"}}]}`
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
	}{
		{"no credit", 200, rejected("12", "REJECTED_NOT_ENOUGH_CREDITS"), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 12},
		{"block list", 200, rejected("14", "REJECTED_DESTINATION_BLOCKLISTED"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 14},
		{"network", 200, rejected("6", "REJECTED_NETWORK"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 6},
		{"test account", 200, rejected("18", "REJECTED_DESTINATION_NOT_REGISTERED"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 18},
		{"flooding filter", 200, rejected("20", "REJECTED_FLOODING_FILTER"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 20},
		{"no route", 200, rejected("19", "REJECTED_ROUTE_NOT_AVAILABLE"), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 19},
		{"unknown status", 200, rejected("999", "REJECTED_SOMETHING_NEW"), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 999},
		{"invalid request", 400, `{"errorCode":"E400"}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, 0},
		{"refused credential", 401, `{"errorCode":"E401"}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 0},
		{"missing scope", 403, `{"errorCode":"E403"}`, refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 0},
		{"throttled", 429, `{"errorCode":"E429"}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 0},
		{"server failure", 500, `{"errorCode":"E500"}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"malformed acceptance", 200, `{"messages":`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"acceptance without an ID", 200, `{"messages":[{"status":{"groupName":"PENDING"}}]}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"redirect", 307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest(baseURL))
				// FORBIDDEN and THROTTLED make the caller hold the whole sender.
				if tc.status == http.StatusOK && tc.kind == v1.FailureKind_FAILURE_KIND_DESTINATION &&
					response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED {
					t.Fatalf("diagnostic = %v", response.GetDiagnostic())
				}
				if err != nil || response.GetOutcome() != tc.outcome || response.GetFailureKind() != tc.kind || response.GetErrorCode() != tc.code {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestAPIKeyGoesOnlyToInfobip(t *testing.T) {
	for mode, executor := range executors(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("request sent to %s", r.Host) }) {
		for _, base := range []string{
			"example.com", "api.infobip.com", "example.api.infobip.com.example.com", "example.com/.api.infobip.com",
			"example.com?.api.infobip.com", "example.com#.api.infobip.com", "user@example.api.infobip.com",
			"example.api.infobip.com:8443", "http://example.api.infobip.com", "example.api.infobip.com/path",
			"a.example.api.infobip.com", "example.apiinfobip.com", "127.0.0.1",
			// One account must have one spelling.
			"https://example.api.infobip.com", "Example.api.infobip.com", "example.api.infobip.com/",
		} {
			t.Run(base+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest(base))
				if err != nil || response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "infobip", SettingsVersion: 1, Credentials: map[string]string{"baseUrl": base, "apiKey": apiKey},
				})
				if err != nil || report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
			})
		}
	}
}

func digest(body string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return mac.Sum(nil)
}

func callback(body, signature string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		ProviderId: "infobip", SettingsVersion: 1, Url: callbackURL, Method: http.MethodPost,
		Credentials: map[string]string{"webhookSecret": secret},
		Settings:    map[string]string{"from": "+385916242493"},
		Headers:     []*v1.CallbackHeader{{Name: "X-Hub-Signature", Values: [][]byte{[]byte(signature)}}},
		Body:        []byte(body),
	}
}

func signed(body string) *v1.VerifyCallbackRequest {
	return callback(body, hex.EncodeToString(digest(body)))
}

// The payloads follow https://www.infobip.com/docs/developer-resources/api-fundamentals/handling-errors
// and the inbound SMS of Infobip's OpenAPI specification.
func report(group, name, errorName, errorID string) string {
	return `{"bulkId":"BULK-ID-123-xyz","messageId":"` + message + `","to":"41793026727",` +
		`"status":{"groupName":"` + group + `","name":"` + name + `"},"error":{"id":` + errorID + `,"name":"` + errorName + `"}}`
}

const reply = `{"results":[{"messageId":"817790313235066447","from":"385916242492","to":"385916242493",` +
	`"text":"QUIZ Correct answer is Paris","cleanText":"Correct answer is Paris","keyword":"QUIZ",` +
	`"receivedAt":"2019-11-09T16:00:00.000+0000","smsCount":1}],"messageCount":1,"pendingMessageCount":0}`

func TestCallbacks(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		t.Run("delivery reports "+mode, func(t *testing.T) {
			body := `{"results":[` +
				report("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", "0") + `,` +
				report("UNDELIVERABLE", "UNDELIVERABLE_NOT_DELIVERED", "EC_UNKNOWN_SUBSCRIBER", "1") + `,` +
				report("REJECTED", "REJECTED_NETWORK", "EC_CONTENT_BLOCKED", "603") + `,` +
				report("EXPIRED", "EXPIRED_EXPIRED", "EC_SOMETHING_NEW", "9999") + `,` +
				report("DELIVERED", "DELIVERED_TO_OPERATOR", "NO_ERROR", "0") + `,` +
				report("PENDING", "PENDING_ENROUTE", "NO_ERROR", "0") + `,` +
				report("EXPIRED", "EXPIRED_DLR_UNKNOWN", "NO_ERROR", "0") + `]}`
			notices := verify(t, signed(body), verified).GetSms().GetNotices()
			want := []struct {
				status v1.DeliveryStatus
				kind   v1.FailureKind
				code   string
			}{
				{v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0, ""},
				{v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, "1"},
				{v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_OPTED_OUT, "603"},
				{v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0, "9999"},
			}
			if len(notices) != len(want) {
				t.Fatalf("unexpected notices: %v", notices)
			}
			for i, notice := range notices {
				if notice.GetMessageId() != message || notice.GetDestination() != "+41793026727" ||
					notice.GetStatus() != want[i].status || notice.GetFailureKind() != want[i].kind || notice.GetCode() != want[i].code {
					t.Errorf("notice %d: %v", i, notice)
				}
			}
			if notices[0].GetEventId() != message+"/DELIVERED_TO_HANDSET" {
				t.Errorf("event = %q", notices[0].GetEventId())
			}
		})
		t.Run("replies "+mode, func(t *testing.T) {
			updates := verify(t, signed(reply), verified).GetSms().GetUpdates()
			if len(updates) != 1 || updates[0].GetDestination() != "+385916242492" || updates[0].GetEventId() != "817790313235066447" ||
				updates[0].GetText() != "QUIZ Correct answer is Paris" {
				t.Fatalf("unexpected updates: %v", updates)
			}
			// A retry is the same event, which the caller deduplicates.
			if again := verify(t, signed(reply), verified).GetSms().GetUpdates(); again[0].GetEventId() != updates[0].GetEventId() {
				t.Fatalf("unstable event: %v", again)
			}
			other := signed(reply)
			other.Settings = map[string]string{"from": "+12025550199"}
			// A STOP to another number of the account is still an opt-out.
			if got := verify(t, other, verified).GetSms().GetUpdates(); len(got) != 1 {
				t.Fatalf("a reply to another number: %v", got)
			}
			other.Settings = nil
			if got := verify(t, other, verified).GetSms().GetUpdates(); len(got) != 1 {
				t.Fatalf("a reply without a sender: %v", got)
			}
		})
		t.Run("signatures "+mode, func(t *testing.T) {
			sum := digest(reply)
			for _, signature := range []string{
				hex.EncodeToString(sum), "sha256=" + hex.EncodeToString(sum),
				base64.StdEncoding.EncodeToString(sum), "sha256=" + base64.StdEncoding.EncodeToString(sum),
			} {
				verify(t, callback(reply, signature), verified)
			}
			verify(t, callback(reply, hex.EncodeToString(digest("other"))), unauthentic)
			verify(t, callback(reply, ""), unauthentic)
			unsigned := signed(reply)
			unsigned.Headers = nil
			verify(t, unsigned, unauthentic)
			noSecret := signed(reply)
			noSecret.Credentials = nil
			verify(t, noSecret, unauthentic)
		})
		t.Run("malformed "+mode, func(t *testing.T) {
			for _, body := range []string{`{"results":`, `{}`} {
				verify(t, signed(body), malformed)
			}
		})
		t.Run("unusable entries "+mode, func(t *testing.T) {
			const stop = `{"messageId":"817790313235066447","from":"385916242492","to":"385916242493","text":"STOP"}`
			const unusable = `{},{"messageId":"1","from":"Example","text":"Hello"},{"messageId":"2","from":"12345","text":"Hello"},` +
				`{"messageId":"3","from":"385916242492"},{"status":{"groupName":"DELIVERED","name":"DELIVERED_TO_HANDSET"}}`
			updates := verify(t, signed(`{"results":[`+unusable+`,`+stop+`]}`), verified).GetSms().GetUpdates()
			if len(updates) != 1 || updates[0].GetText() != "STOP" {
				t.Fatalf("unexpected updates: %v", updates)
			}
			delivered := report("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", "0")
			notices := verify(t, signed(`{"results":[`+unusable+`,`+delivered+`]}`), verified).GetSms().GetNotices()
			if len(notices) != 1 {
				t.Fatalf("unexpected notices: %v", notices)
			}
			mixed := verify(t, signed(`{"results":[`+delivered+`,`+stop+`]}`), verified).GetSms()
			if got := mixed.GetUpdates(); len(got) != 1 || len(mixed.GetNotices()) != 1 || got[0].GetOptedOut() {
				t.Fatalf("a STOP beside a report: %v", got)
			}
		})
		t.Run("flooding report "+mode, func(t *testing.T) {
			body := `{"results":[` + report("REJECTED", "REJECTED_FLOODING_FILTER", "EC_DESTINATION_FLOODING", "1") + `]}`
			notices := verify(t, signed(body), verified).GetSms().GetNotices()
			if len(notices) != 1 || notices[0].GetFailureKind() != v1.FailureKind_FAILURE_KIND_DESTINATION {
				t.Fatalf("unexpected notices: %v", notices)
			}
		})
	}
}

func TestCheckConnection(t *testing.T) {
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for _, tc := range []struct {
		name   string
		status int
		body   string
		access v1.CheckState
		issue  v1.IssueKind
		amount float64
	}{
		{"available", 200, `{"balance":47.79134,"currency":"EUR"}`, available, 0, 47.79134},
		{"no balance scope", 403, `{}`, available, 0, 0},
		{"refused key", 401, `{}`, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		{"throttled", 429, `{}`, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, 0},
		{"server failure", 502, `{}`, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0},
		{"malformed", 200, `<html>`, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Host != baseURL || r.URL.Path != "/account/1/balance" {
				t.Error("expected a balance read")
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "infobip", SettingsVersion: 1, Credentials: map[string]string{"baseUrl": baseURL, "apiKey": apiKey},
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue ||
					report.GetAccountBalance().GetAmount() != tc.amount {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
				if tc.access == available {
					features := report.GetFeatures()
					if len(features) != 2 || features[0].GetCapability() != v1.Capability_CAPABILITY_SMS_SEND ||
						features[1].GetCapability() != v1.Capability_CAPABILITY_WHATSAPP_SEND {
						t.Fatalf("features: %v", features)
					}
				}
				// The base URL is what the member typed, so it identifies no account.
				if report.GetAccountId() != "" {
					t.Fatalf("account = %q", report.GetAccountId())
				}
			})
		}
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	saved := registry(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"messages":[{"messageId":"`+message+`","status":{"groupName":"PENDING"}}]}`)
	})
	integrationstest.SettingsVersions(t, saved, "infobip",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				ProviderId: "infobip", SettingsVersion: version, Credentials: example.Account, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
