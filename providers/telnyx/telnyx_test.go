package telnyx_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telnyx"
)

const (
	apiKey       = "KEY_example"
	message      = "ac012cbf-5e09-46af-a69a-7c0e2d90993c"
	profile      = "83d2343b-553f-4c5f-b8c8-fd27004f94bf"
	organization = "9d76d591-1b7d-405d-8c64-1320ee070245"
	callbackURL  = "https://example.com/hooks/fixture"
)

// redirect sends every request to the fixture and keeps the host it was meant for.
type redirect struct{ fixture *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme, clone.URL.Host = r.fixture.Scheme, r.fixture.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// executors are the adapter embedded and over gRPC, calling the handler in Telnyx's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	fixture := httptest.NewServer(handler)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(telnyx.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func sendRequest(settings map[string]string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account:  &v1.Account{ProviderId: "telnyx", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": apiKey})},
		Settings: settings, To: "+12025550101", Body: "Example", DeliveryCallbackUrl: callbackURL,
	}
}

func TestSendersAreSentAsTelnyxNamesThem(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings map[string]string
		sender   map[string]any
	}{
		{"number", map[string]string{"senderKind": "number", "from": "+12025550102"}, map[string]any{"from": "+12025550102"}},
		{"short code", map[string]string{"senderKind": "number", "from": "40404"}, map[string]any{"from": "40404"}},
		{"alphanumeric", map[string]string{"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": profile},
			map[string]any{"from": "Example", "messaging_profile_id": profile}},
		{"number pool", map[string]string{"senderKind": "profile", "from": profile}, map[string]any{"messaging_profile_id": profile}},
	} {
		want := map[string]any{"to": "+12025550101", "text": "Example", "webhook_url": callbackURL, "use_profile_webhooks": false}
		for name, value := range tc.sender {
			want[name] = value
		}
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || r.Host != "api.telnyx.com" ||
				r.URL.Path != "/v2/messages" || r.Header.Get("Authorization") != "Bearer "+apiKey || !reflect.DeepEqual(got, want) {
				t.Errorf("unexpected send: %s %s %v", r.Method, r.URL.Path, got)
			}
			_, _ = io.WriteString(w, `{"data":{"record_type":"message","id":"`+message+`","to":[{"phone_number":"+12025550101","status":"queued"}]}}`)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest(tc.settings))
				if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
		code    int32
	}{
		{"opted out", 400, `{"errors":[{"code":"40300","title":"Blocked due to STOP message"}]}`, refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 40300},
		{"invalid destination", 400, `{"errors":[{"code":"40310"}]}`, refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 40310},
		{"number types", 400, `{"errors":[{"code":"40301"}]}`, refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 40301},
		{"region not allowed", 403, `{"errors":[{"code":"40309"}]}`, refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 40309},
		{"incompatible types", 400, `{"errors":[{"code":"40319"}]}`, refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 40319},
		{"spend limit", 403, `{"errors":[{"code":"40333"}]}`, refused, v1.FailureKind_FAILURE_KIND_QUOTA, 40333},
		{"refused credential", 401, `{"errors":[{"code":"10009"}]}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 10009},
		{"throttled", 429, `{"errors":[{"code":"10011"}]}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 10011},
		{"unknown code", 400, `{"errors":[{"code":"49999"}]}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, 49999},
		{"unreadable refusal", 404, `<html>`, refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 0},
		{"server failure", 503, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"malformed acceptance", 200, `{"data":`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"redirect", 307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest(map[string]string{"senderKind": "number", "from": "+12025550102"}))
				// FORBIDDEN makes the caller hold the whole sender.
				if tc.kind == v1.FailureKind_FAILURE_KIND_DESTINATION && response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED {
					t.Fatalf("diagnostic = %v", response.GetResult().GetDiagnostic())
				}
				if err != nil || response.GetResult().GetOutcome() != tc.outcome || response.GetResult().GetFailureKind() != tc.kind || response.GetResult().GetErrorCode() != tc.code {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestIncompleteSenderIsRefusedWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), sendRequest(map[string]string{"senderKind": "alphanumeric", "from": "Example"}))
			if err != nil || response.GetResult().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
				t.Fatalf("unexpected result: %v, %v", response, err)
			}
		})
	}
}

// signed is a callback as Telnyx signs it: the timestamp, a bar and the body.
func signed(private ed25519.PrivateKey, public ed25519.PublicKey, at time.Time, body string) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	signature := ed25519.Sign(private, []byte(timestamp+"|"+body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{
			ProviderId: "telnyx", SettingsVersion: 1,
			Access: integrations.ByCredentials(map[string]string{"publicKey": base64.StdEncoding.EncodeToString(public)}),
		},
		Url: callbackURL, Method: http.MethodPost,
		Settings: map[string]string{"senderKind": "number", "from": "+17735550002"},
		Headers: []*v1.CallbackHeader{
			{Name: "telnyx-signature-ed25519", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(signature))}},
			{Name: "Telnyx-Timestamp", Values: [][]byte{[]byte(timestamp)}},
		},
		Body: []byte(body),
	}
}

// The payloads follow https://developers.telnyx.com/docs/messaging/messages/receiving-webhooks
func report(status, errors string) string {
	return `{"data":{"event_type":"message.finalized","id":"4ee8c3a6-4995-4309-a3c6-38e3db9ea4be",` +
		`"occurred_at":"2024-01-15T21:32:14.148+00:00","record_type":"event","payload":{"direction":"outbound",` +
		`"id":"` + message + `","errors":` + errors + `,"messaging_profile_id":"` + profile + `",` +
		`"organization_id":"` + organization + `","from":{"phone_number":"+13125550001"},` +
		`"to":[{"phone_number":"+13125550002","status":"` + status + `"}],"type":"SMS"}},` +
		`"meta":{"attempt":1,"delivered_to":"https://example.com/webhooks"}}`
}

const reply = `{"data":{"event_type":"message.received","id":"b301ed3f-1490-491f-995f-6e64e69674d4",` +
	`"occurred_at":"2024-01-15T20:16:07.588+00:00","record_type":"event","payload":{"direction":"inbound",` +
	`"id":"84cca175-9755-4859-b67f-4730d7f58aa3","messaging_profile_id":"740572b6-099c-44a1-89b9-6c92163bc68d",` +
	`"from":{"carrier":"Example","phone_number":"+13125550001"},"text":"STOP",` +
	`"to":[{"phone_number":"+17735550002","status":"webhook_delivered"}],"type":"SMS"}}}`

func TestCallbacks(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, forger, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		t.Run("delivery reports "+mode, func(t *testing.T) {
			for _, tc := range []struct {
				status, errors string
				verdict        v1.DeliveryStatus
				kind           v1.FailureKind
				code           string
			}{
				{"delivered", `[]`, v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0, ""},
				{"delivery_failed", `[{"code":"40001"}]`, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_DESTINATION, "40001"},
				{"sending_failed", `[{"code":"40300"}]`, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0, "40300"},
				{"expired", `[]`, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0, ""},
			} {
				notices := verify(t, signed(private, public, time.Now(), report(tc.status, tc.errors)), verified).GetSms().GetNotices()
				if len(notices) != 1 || notices[0].GetMessageId() != message || notices[0].GetEventId() != message+"/"+tc.status ||
					notices[0].GetStatus() != tc.verdict || notices[0].GetFailureKind() != tc.kind || notices[0].GetCode() != tc.code ||
					notices[0].GetDestination() != "+13125550002" {
					t.Fatalf("%s: unexpected notices: %v", tc.status, notices)
				}
			}
			for _, status := range []string{"sent", "delivery_unconfirmed"} {
				if response := verify(t, signed(private, public, time.Now(), report(status, `[]`)), verified); response.GetResult() != nil {
					t.Fatalf("%s is not final: %v", status, response)
				}
			}
		})
		t.Run("replies "+mode, func(t *testing.T) {
			for _, settings := range []map[string]string{
				{"senderKind": "number", "from": "+17735550002"},
				{"senderKind": "profile", "from": "740572b6-099c-44a1-89b9-6c92163bc68d"},
				{"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": "740572b6-099c-44a1-89b9-6c92163bc68d"},
			} {
				req := signed(private, public, time.Now(), reply)
				req.Settings = settings
				updates := verify(t, req, verified).GetSms().GetUpdates()
				if len(updates) != 1 || updates[0].GetDestination() != "+13125550001" || updates[0].GetText() != "STOP" ||
					updates[0].GetEventId() != "84cca175-9755-4859-b67f-4730d7f58aa3" {
					t.Fatalf("unexpected updates: %v", updates)
				}
			}
			// Only the Provider's own STOP verdict is an opt-out: a reply it did not answer itself, or
			// answered as HELP or START, is not.
			for keyword, optedOut := range map[string]bool{"STOP": true, "HELP": false, "START": false} {
				answered := strings.Replace(reply, `"direction":"inbound",`, `"direction":"inbound","autoresponse_type":"`+keyword+`",`, 1)
				updates := verify(t, signed(private, public, time.Now(), answered), verified).GetSms().GetUpdates()
				if len(updates) != 1 || updates[0].GetOptedOut() != optedOut {
					t.Fatalf("%s: unexpected updates: %v", keyword, updates)
				}
			}
			if updates := verify(t, signed(private, public, time.Now(), reply), verified).GetSms().GetUpdates(); updates[0].GetOptedOut() {
				t.Fatalf("a reply Telnyx gave no verdict on: %v", updates)
			}
			// A STOP to another number of the account is still an opt-out.
			for _, settings := range []map[string]string{
				{"senderKind": "number", "from": "+12025550199"},
				{"senderKind": "profile", "from": profile},
				{"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": profile},
				nil,
			} {
				other := signed(private, public, time.Now(), reply)
				other.Settings = settings
				if updates := verify(t, other, verified).GetSms().GetUpdates(); len(updates) != 1 {
					t.Fatalf("a reply to another sender of %v: %v", settings, updates)
				}
			}
		})
		t.Run("rejections "+mode, func(t *testing.T) {
			body := report("delivered", `[]`)
			verify(t, signed(forger, public, time.Now(), body), unauthentic)
			verify(t, signed(private, public, time.Now().Add(-6*time.Minute), body), unauthentic)
			verify(t, signed(private, public, time.Now().Add(6*time.Minute), body), unauthentic)
			altered := signed(private, public, time.Now(), body)
			altered.Body = []byte(reply)
			verify(t, altered, unauthentic)
			verify(t, signed(private, public, time.Now(), `{"data":`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
		})
	}
}

func TestCheckConnection(t *testing.T) {
	profiles := `{"data":[{"record_type":"messaging_profile","id":"` + profile + `","organization_id":"` + organization + `"}]}`
	balance := `{"data":{"record_type":"balance","balance":"300.00","currency":"USD"}}`
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		balanceStatus int
		access        v1.CheckState
		issue         v1.IssueKind
		amount        float64
	}{
		{"available", 200, profiles, 200, v1.CheckState_CHECK_STATE_AVAILABLE, 0, 300},
		{"no balance permission", 200, profiles, 403, v1.CheckState_CHECK_STATE_AVAILABLE, 0, 0},
		{"no messaging profile", 200, `{"data":[]}`, 200, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 0},
		{"refused key", 401, `{}`, 200, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		{"missing permission", 403, `{}`, 200, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, 0},
		{"throttled", 429, `{}`, 200, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED, 0},
		{"server failure", 500, `{}`, 200, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0},
		{"malformed", 200, `<html>`, 200, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Error("a check only reads")
			}
			if r.URL.Path == "/v2/balance" {
				w.WriteHeader(tc.balanceStatus)
				_, _ = io.WriteString(w, balance)
				return
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: "telnyx", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": apiKey})},
				})
				if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue ||
					report.GetAccountBalance().GetAmount() != tc.amount {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
				if tc.access == v1.CheckState_CHECK_STATE_AVAILABLE && report.GetAccountId() != organization {
					t.Fatalf("account = %q", report.GetAccountId())
				}
			})
		}
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"id":"`+message+`"}}`)
	}))
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(telnyx.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, "telnyx",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				Account: &v1.Account{ProviderId: "telnyx", SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
