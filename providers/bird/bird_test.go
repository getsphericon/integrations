package bird_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bird"
)

const (
	apiKey      = "bk_us1_example"
	message     = "sms_01krdgeqcxet5s7t44vh8rt9mg"
	workspace   = "ws_01krdgeqcxet5s7t44vh8rt9mg"
	profile     = "mpr_01krdg90h2m8k4v7p1x6j5n3qr"
	eventID     = "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W"
	secret      = "example-secret"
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
	if err := registry.Register(bird.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in Bird's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func account(region, key string) map[string]string {
	return map[string]string{"region": region, "apiKey": key}
}

func sendRequest(settings map[string]string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		ProviderId: "bird", SettingsVersion: 1, Credentials: account("us1", apiKey),
		Settings: settings, To: "+12025550101", Body: "Example", DeliveryCallbackUrl: callbackURL,
	}
}

func numberSender() map[string]string {
	return map[string]string{"senderKind": "number", "from": "+12025550102"}
}

func TestSendersAreSentAsBirdNamesThem(t *testing.T) {
	for _, tc := range []struct {
		name, region, key string
		settings          map[string]string
		want              map[string]any
	}{
		{"number", "us1", apiKey, numberSender(), map[string]any{"from": "+12025550102", "category": "marketing"}},
		{"short code in Europe", "eu1", "bk_eu1_example", map[string]string{"senderKind": "number", "from": "24680", "category": "transactional"},
			map[string]any{"from": "24680", "category": "transactional"}},
		{"alphanumeric", "us1", apiKey, map[string]string{"senderKind": "alphanumeric", "from": "My-Brand", "category": "service"},
			map[string]any{"from": "My-Brand", "category": "service"}},
		{"profile", "us1", apiKey, map[string]string{"senderKind": "profile", "from": profile, "category": "authentication"},
			map[string]any{"messaging_profile_id": profile, "category": "authentication", "options": map[string]any{"callback_url": nil}}},
	} {
		tc.want["to"], tc.want["text"] = "+12025550101", "Example"
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost ||
				r.Host != tc.region+".platform.bird.com" || r.URL.Path != "/v1/sms/messages" ||
				r.Header.Get("Authorization") != "Bearer "+tc.key || r.Header.Get("Content-Type") != "application/json" ||
				!reflect.DeepEqual(got, tc.want) {
				t.Errorf("unexpected send: %s %s%s %v", r.Method, r.Host, r.URL.Path, got)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"`+message+`","direction":"outbound","status":"accepted","to":"+12025550101"}`)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				req := sendRequest(tc.settings)
				req.Credentials = account(tc.region, tc.key)
				response, err := executor.SendSMS(t.Context(), req)
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func refusal(code string) string {
	return `{"error":{"type":"validation_error","code":"` + code + `","message":"Example","request_id":"req_example"}}`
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
		{"suppressed", 422, refusal("E12077"), refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 12077},
		{"preference", 422, refusal("E25000"), refused, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 25000},
		{"invalid recipient", 422, refusal("E12087"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 12087},
		{"country not enabled", 422, refusal("E12020"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 12020},
		{"sender not registered for the country", 422, refusal("E12014"), refused, v1.FailureKind_FAILURE_KIND_DESTINATION, 12014},
		{"unknown messaging profile", 422, refusal("E12127"), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 12127},
		{"too long", 422, refusal("E12001"), refused, v1.FailureKind_FAILURE_KIND_CONTENT, 12001},
		{"sender not held", 422, refusal("E12056"), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 12056},
		{"missing scope", 403, refusal("E02035"), refused, v1.FailureKind_FAILURE_KIND_PERMISSION, 2035},
		{"refused key", 401, refusal("E02072"), refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 2072},
		{"empty wallet", 402, refusal("E07001"), refused, v1.FailureKind_FAILURE_KIND_QUOTA, 7001},
		{"no rate", 402, refusal("E07003"), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 7003},
		{"throttled", 429, refusal("E01003"), refused, v1.FailureKind_FAILURE_KIND_THROTTLED, 1003},
		{"wrong region", 421, refusal("E01010"), refused, v1.FailureKind_FAILURE_KIND_VALIDATION, 1010},
		{"reused idempotency key", 409, refusal("E01005"), refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 1005},
		{"unreadable refusal", 404, `<html>`, refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 0},
		{"in progress", 409, refusal("E01004"), unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"canceled", 499, refusal("E01036"), unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"timeout", 408, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"server failure", 503, refusal("E12000"), unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"malformed acceptance", 202, `{"id":`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"no message id", 202, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"oversized", 202, string(make([]byte, 65<<10)), unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
		{"redirect", 307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, 0},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest(numberSender()))
				if err != nil || response.GetOutcome() != tc.outcome || response.GetFailureKind() != tc.kind || response.GetErrorCode() != tc.code {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestBadSettingsAreRefusedWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, change := range map[string]func(*v1.SendSMSRequest){
			"key of the other region": func(r *v1.SendSMSRequest) { r.Credentials = account("eu1", apiKey) },
			"unknown region":          func(r *v1.SendSMSRequest) { r.Credentials = account("example.com/", apiKey) },
			"key with a newline":      func(r *v1.SendSMSRequest) { r.Credentials = account("us1", "bk_us1_a\nb") },
			"unknown category":        func(r *v1.SendSMSRequest) { r.Settings["category"] = "other" },
			"short alphanumeric":      func(r *v1.SendSMSRequest) { r.Settings = map[string]string{"senderKind": "alphanumeric", "from": "ab"} },
			"digits as alphanumeric": func(r *v1.SendSMSRequest) {
				r.Settings = map[string]string{"senderKind": "alphanumeric", "from": "12345"}
			},
			"bad profile":        func(r *v1.SendSMSRequest) { r.Settings = map[string]string{"senderKind": "profile", "from": "mpr_x"} },
			"national recipient": func(r *v1.SendSMSRequest) { r.To = "2025550101" },
			"empty body":         func(r *v1.SendSMSRequest) { r.Body = "" },
		} {
			t.Run(name+" "+mode, func(t *testing.T) {
				req := sendRequest(numberSender())
				change(req)
				response, err := executor.SendSMS(t.Context(), req)
				if err != nil || response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

// signature is one Standard Webhooks signature of the body.
func signature(key, timestamp, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(eventID + "." + timestamp + "." + body))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signed(key string, at time.Time, body string) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	return &v1.VerifyCallbackRequest{
		ProviderId: "bird", SettingsVersion: 1, Url: callbackURL, Method: http.MethodPost,
		Credentials: map[string]string{"webhookSecret": "whsec_" + base64.StdEncoding.EncodeToString([]byte(secret))},
		Headers: []*v1.CallbackHeader{
			{Name: "Webhook-Id", Values: [][]byte{[]byte(eventID)}},
			{Name: "Webhook-Timestamp", Values: [][]byte{[]byte(timestamp)}},
			{Name: "Webhook-Signature", Values: [][]byte{[]byte(signature(key, timestamp, body))}},
		},
		Body: []byte(body),
	}
}

// The payloads follow https://bird.com/docs/guides/sms/events
func report(kind, failure string) string {
	body := `{"type":"` + kind + `","timestamp":"2026-06-10T14:30:12Z","data":{"sms_id":"` + message + `",` +
		`"workspace_id":"` + workspace + `","content_type":"sms","from":"+12025550188","to":"+15551234567",` +
		`"country_code":"US","segments":{"count":1,"encoding":"GSM_7BIT","characters":41}`
	if failure != "" {
		body += `,"error":{"code":"` + failure + `","description":"carrier_rejected","carrier_error_code":"104",` +
			`"occurred_at":"2026-06-10T14:30:12Z","permanent":true}`
	}
	return body + `}}`
}

const reply = `{"type":"sms.received","timestamp":"2026-06-10T14:32:18Z","data":{"sms_id":"` + message + `",` +
	`"workspace_id":"` + workspace + `","content_type":"sms","from":"+15551234567","to":"+12025550188",` +
	`"country_code":"US","text":"STOP","segments":{"count":1,"encoding":"GSM_7BIT","characters":4}}}`

func suppression(reason string) string {
	return `{"type":"sms_suppression.created","timestamp":"2026-08-25T14:52:03.192524705Z","data":{` +
		`"suppression_id":"ssu_01krdgeqcxet5s7t44vh8rt9mg","destination":"+15550001234","originator":"+15557654321",` +
		`"reason":"` + reason + `","workspace_id":"` + workspace + `"}}`
}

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
		undelivered := v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
		t.Run("delivery reports "+mode, func(t *testing.T) {
			for _, tc := range []struct {
				kind, failure string
				status        v1.DeliveryStatus
				failureKind   v1.FailureKind
			}{
				{"sms.delivered", "", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0},
				{"sms.undelivered", "unreachable", undelivered, 0},
				{"sms.failed", "invalid_destination", undelivered, v1.FailureKind_FAILURE_KIND_DEAD_NUMBER},
				{"sms.failed", "recipient_opted_out", undelivered, v1.FailureKind_FAILURE_KIND_OPTED_OUT},
				{"sms.failed", "sender_unregistered", undelivered, v1.FailureKind_FAILURE_KIND_PERMISSION},
				{"sms.rejected", "insufficient_balance", undelivered, v1.FailureKind_FAILURE_KIND_QUOTA},
				{"sms.expired", "unknown", undelivered, 0},
			} {
				notices := verify(t, signed(secret, time.Now(), report(tc.kind, tc.failure)), verified).GetSms().GetNotices()
				if len(notices) != 1 || notices[0].GetEventId() != eventID || notices[0].GetMessageId() != message ||
					notices[0].GetDestination() != "+15551234567" || notices[0].GetStatus() != tc.status ||
					notices[0].GetFailureKind() != tc.failureKind || notices[0].GetCode() != tc.failure {
					t.Fatalf("%s %s: unexpected notices: %v", tc.kind, tc.failure, notices)
				}
			}
			for _, body := range []string{report("sms.accepted", ""), report("sms.sent", ""), `{"type":"sms.delivered","test":true}`} {
				if response := verify(t, signed(secret, time.Now(), body), verified); response.GetResult() != nil {
					t.Fatalf("%s: %v", body, response)
				}
			}
		})
		t.Run("replies and opt-outs "+mode, func(t *testing.T) {
			updates := verify(t, signed(secret, time.Now(), reply), verified).GetSms().GetUpdates()
			if len(updates) != 1 || updates[0].GetEventId() != eventID || updates[0].GetMessageId() != message ||
				updates[0].GetDestination() != "+15551234567" || updates[0].GetText() != "STOP" ||
				updates[0].GetCountry() != "US" || updates[0].GetOptedOut() {
				t.Fatalf("unexpected updates: %v", updates)
			}
			for _, reason := range []string{"keyword_stop", "carrier_opted_out"} {
				updates := verify(t, signed(secret, time.Now(), suppression(reason)), verified).GetSms().GetUpdates()
				if len(updates) != 1 || updates[0].GetEventId() != eventID || updates[0].GetDestination() != "+15550001234" ||
					!updates[0].GetOptedOut() {
					t.Fatalf("%s: unexpected updates: %v", reason, updates)
				}
			}
			if response := verify(t, signed(secret, time.Now(), suppression("manual")), verified); response.GetResult() != nil {
				t.Fatalf("a manual suppression is not the person's opt-out: %v", response)
			}
		})
		t.Run("rotation "+mode, func(t *testing.T) {
			req := signed("new-secret", time.Now(), reply)
			timestamp := string(req.Headers[1].Values[0])
			req.Headers[2].Values[0] = []byte(string(req.Headers[2].Values[0]) + " " + signature(secret, timestamp, reply))
			verify(t, req, verified)
		})
		t.Run("rejections "+mode, func(t *testing.T) {
			verify(t, signed("forged", time.Now(), reply), unauthentic)
			verify(t, signed(secret, time.Now().Add(-6*time.Minute), reply), unauthentic)
			verify(t, signed(secret, time.Now().Add(6*time.Minute), reply), unauthentic)
			altered := signed(secret, time.Now(), reply)
			altered.Body = []byte(suppression("keyword_stop"))
			verify(t, altered, unauthentic)
			unset := signed("", time.Now(), reply)
			unset.Credentials = nil
			verify(t, unset, unauthentic)
			for _, body := range []string{`{"type":`, `{}`, `{"type":"sms.delivered"}`, `{"type":"sms.received","data":{}}`,
				`{"type":"sms_suppression.created","data":{"reason":"keyword_stop"}}`} {
				verify(t, signed(secret, time.Now(), body), malformed)
			}
		})
	}
}

func TestCheckConnection(t *testing.T) {
	found := `{"id":"` + workspace + `","organization_id":"org_01krdgeqcxet5s7t44vh8rt9mg","name":"Example","suspended_at":null}`
	suspended := `{"id":"` + workspace + `","suspended_at":"2026-06-10T14:30:00Z"}`
	for _, tc := range []struct {
		name            string
		status          int
		body            string
		access, feature v1.CheckState
		issue           v1.IssueKind
	}{
		{"available", 200, found, v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, 0},
		{"suspended", 200, suspended, v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0},
		{"refused key", 401, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{"wrong region", 421, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{"missing scope", 403, `{}`, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{"throttled", 429, `{}`, v1.CheckState_CHECK_STATE_UNKNOWN, 0, v1.IssueKind_ISSUE_KIND_THROTTLED},
		{"server failure", 500, `{}`, v1.CheckState_CHECK_STATE_UNKNOWN, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{"malformed", 200, `<html>`, v1.CheckState_CHECK_STATE_UNKNOWN, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Host != "us1.platform.bird.com" || r.URL.Path != "/v1/workspace" ||
				r.Header.Get("Authorization") != "Bearer "+apiKey {
				t.Errorf("unexpected check: %s %s%s", r.Method, r.Host, r.URL.Path)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "bird", SettingsVersion: 1, Credentials: account("us1", apiKey),
				})
				var feature v1.CheckState
				if features := report.GetFeatures(); len(features) == 1 {
					feature = features[0].GetAvailability()
				}
				if err != nil || report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue || feature != tc.feature {
					t.Fatalf("unexpected report: %v, %v", report, err)
				}
				if tc.access == v1.CheckState_CHECK_STATE_AVAILABLE && report.GetAccountId() != workspace {
					t.Fatalf("account = %q", report.GetAccountId())
				}
			})
		}
	}
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		t.Run("key of the other region "+mode, func(t *testing.T) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: "bird", SettingsVersion: 1, Credentials: account("eu1", apiKey),
			})
			if err != nil || report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Fatalf("unexpected report: %v, %v", report, err)
			}
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	versioned := registry(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"id":"`+message+`"}`)
	})
	integrationstest.SettingsVersions(t, versioned, "bird",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				ProviderId: "bird", SettingsVersion: version, Credentials: example.Account, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
