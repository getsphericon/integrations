package sinch_test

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
	"github.com/getsphericon/integrations/providers/sinch"
)

const (
	project = "c36f3d3d-1513-4edd-ae42-11995557ff61"
	app     = "01EB37HMH1M6SV18BSNS3G135H"
	message = "01EQ8235TD19N21XQTH12B145D"
	secret  = "example-webhook-secret"
	token   = `{"access_token":"example-token","token_type":"Bearer","expires_in":3600}`
)

func credentials() map[string]string {
	return map[string]string{
		"region": "eu", "projectId": project, "appId": app, "keyId": "key", "keySecret": "key-secret", "webhookSecret": secret,
	}
}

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
	if err := registry.Register(sinch.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return registry
}

// executors are the adapter embedded and over gRPC, calling the handler in Sinch's place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	registry := registry(t, handler)
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

// answering gives a token and then the status and body to the request that uses it.
func answering(tokenStatus, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://example.com/")
		if r.Host == "auth.sinch.com" {
			w.WriteHeader(tokenStatus)
			_, _ = io.WriteString(w, token)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		ProviderId: "sinch", SettingsVersion: 1, Credentials: credentials(), Settings: map[string]string{"from": "Example"},
		To: "+12025550101", Body: "Example", DeliveryCallbackUrl: "https://example.com/hooks/fixture",
	}
}

func TestSendRequest(t *testing.T) {
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"app_id":"`+app+`",
		"recipient":{"identified_by":{"channel_identities":[{"channel":"SMS","identity":"+12025550101"}]}},
		"message":{"text_message":{"text":"Example"}},"channel_priority_order":["SMS"],
		"channel_properties":{"SMS_SENDER":"Example"}}`), &want); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "auth.sinch.com" {
			id, key, _ := r.BasicAuth()
			if r.Method != http.MethodPost || r.URL.Path != "/oauth2/token" || r.PostFormValue("grant_type") != "client_credentials" ||
				id != "key" || key != "key-secret" {
				t.Errorf("unexpected token request: %s %s", r.Method, r.URL.Path)
			}
			_, _ = io.WriteString(w, token)
			return
		}
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost ||
			r.Host != "eu.conversation.api.sinch.com" || r.URL.Path != "/v1/projects/"+project+"/messages:send" ||
			r.Header.Get("Authorization") != "Bearer example-token" || !reflect.DeepEqual(got, want) {
			t.Errorf("unexpected send: %s %s %v", r.Method, r.URL.Path, got)
		}
		_, _ = io.WriteString(w, `{"message_id":"`+message+`","accepted_time":"2020-11-17T15:00:00Z"}`)
	}) {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendSMS(t.Context(), sendRequest())
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != message {
				t.Fatalf("unexpected result: %v, %v", response, err)
			}
		})
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	transport := v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE
	unknown := v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN
	for _, tc := range []struct {
		name        string
		tokenStatus int
		status      int
		body        string
		outcome     v1.SendOutcome
		diagnostic  v1.Diagnostic
		kind        v1.FailureKind
	}{
		{"wrong key", 401, 0, "", refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"token failure", 503, 0, "", refused, transport, 0},
		{"token redirect", 307, 0, "", refused, transport, 0},
		{"validation", 200, 400, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_VALIDATION},
		{"refused token", 200, 401, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"balance", 200, 402, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"forbidden", 200, 403, `{"error":{"code":403,"status":"UNAUTHORIZED"}}`, refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"throttled", 200, 429, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		{"unexplained", 200, 404, `<html>`, refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 0},
		{"request timeout", 200, 408, ``, unconfirmed, unknown, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"server failure", 200, 500, `{}`, unconfirmed, unknown, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"redirect", 200, 307, ``, unconfirmed, unknown, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"malformed acceptance", 200, 200, `{"message_id":`, unconfirmed, unknown, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"acceptance without an id", 200, 200, `{}`, unconfirmed, unknown, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		for mode, executor := range executors(t, answering(tc.tokenStatus, tc.status, tc.body)) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.SendSMS(t.Context(), sendRequest())
				if err != nil || response.GetOutcome() != tc.outcome || response.GetDiagnostic() != tc.diagnostic ||
					response.GetFailureKind() != tc.kind {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

func TestBadSettingsAreRefusedWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		for name, value := range map[string]string{"region": "example.com/", "projectId": "../other", "keyId": "a:b"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				request := sendRequest()
				request.Credentials[name] = value
				response, err := executor.SendSMS(t.Context(), request)
				if err != nil || response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
	}
}

// signed is a callback as Sinch signs it: the body, the nonce and the timestamp, joined by dots.
func signed(key string, at time.Time, body string) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(body + ".nonce." + timestamp))
	header := func(name, value string) *v1.CallbackHeader {
		return &v1.CallbackHeader{Name: name, Values: [][]byte{[]byte(value)}}
	}
	return &v1.VerifyCallbackRequest{
		ProviderId: "sinch", SettingsVersion: 1, Url: "https://example.com/hooks/fixture", Method: http.MethodPost,
		Credentials: map[string]string{"webhookSecret": secret},
		Headers: []*v1.CallbackHeader{
			header("x-sinch-webhook-signature", base64.StdEncoding.EncodeToString(mac.Sum(nil))),
			header("x-sinch-webhook-signature-nonce", "nonce"),
			header("x-sinch-webhook-signature-timestamp", timestamp),
		},
		Body: []byte(body),
	}
}

// The payloads follow https://developers.sinch.com/docs/conversation/callbacks
func envelope(event string) string {
	return `{"app_id":"` + app + `","accepted_time":"2020-11-17T16:05:45Z","event_time":"2020-11-17T16:05:45Z",` +
		`"project_id":"` + project + `",` + event + `}`
}

func report(channel, status, reason string) string {
	return envelope(`"message_delivery_report":{"message_id":"` + message + `","conversation_id":"","status":"` + status + `",` +
		`"channel_identity":{"channel":"` + channel + `","identity":"46702571492","app_id":""},"contact_id":"",` +
		`"reason":{"code":"` + reason + `","description":"Example"},"metadata":"","processing_mode":"DISPATCH"}`)
}

func reply(channel, direction, identity string) string {
	return envelope(`"message":{"id":"` + message + `","direction":"` + direction + `","contact_message":{"text_message":{"text":"STOP"}},` +
		`"channel_identity":{"channel":"` + channel + `","identity":"` + identity + `","app_id":""},"sender_id":"12025550102"}`)
}

func optOut(channel, status, request string) string {
	return envelope(`"opt_out_notification":{"request_id":"` + request + `","contact_id":"","channel":"` + channel + `",` +
		`"identity":"46702571492","status":"` + status + `"}`)
}

func TestCallbacks(t *testing.T) {
	verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for mode, executor := range executors(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome || response.GetSignedNonce() != "" {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		now := func(body string) *v1.VerifyCallbackRequest { return signed(secret, time.Now(), body) }
		t.Run("delivery reports "+mode, func(t *testing.T) {
			for _, tc := range []struct {
				status, reason string
				verdict        v1.DeliveryStatus
				kind           v1.FailureKind
			}{
				{"DELIVERED", "", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0},
				{"FAILED", "RECIPIENT_NOT_REACHABLE", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_DESTINATION},
				{"FAILED", "RECIPIENT_NOT_OPTED_IN", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0},
			} {
				notices := verify(t, now(report("SMS", tc.status, tc.reason)), verified).GetSms().GetNotices()
				if len(notices) != 1 || notices[0].GetMessageId() != message || notices[0].GetEventId() != message+"/"+tc.status ||
					notices[0].GetStatus() != tc.verdict || notices[0].GetFailureKind() != tc.kind || notices[0].GetCode() != tc.reason ||
					notices[0].GetDestination() != "+46702571492" {
					t.Fatalf("%s: unexpected notices: %v", tc.status, notices)
				}
			}
		})
		t.Run("replies "+mode, func(t *testing.T) {
			for _, identity := range []string{"46702571492", "+46702571492"} {
				updates := verify(t, now(reply("SMS", "TO_APP", identity)), verified).GetSms().GetUpdates()
				if len(updates) != 1 || updates[0].GetDestination() != "+46702571492" || updates[0].GetText() != "STOP" ||
					updates[0].GetEventId() != message || updates[0].GetOptedOut() {
					t.Fatalf("unexpected updates: %v", updates)
				}
			}
		})
		t.Run("opt-outs "+mode, func(t *testing.T) {
			for _, request := range []string{"request", ""} {
				updates := verify(t, now(optOut("SMS", "OPT_OUT_SUCCEEDED", request)), verified).GetSms().GetUpdates()
				again := verify(t, now(optOut("SMS", "OPT_OUT_SUCCEEDED", request)), verified).GetSms().GetUpdates()
				if len(updates) != 1 || updates[0].GetDestination() != "+46702571492" || !updates[0].GetOptedOut() ||
					updates[0].GetEventId() == "" || updates[0].GetEventId() != again[0].GetEventId() {
					t.Fatalf("unexpected updates: %v", updates)
				}
			}
		})
		t.Run("ignored "+mode, func(t *testing.T) {
			for _, body := range []string{
				report("WHATSAPP", "DELIVERED", ""), report("SMS", "QUEUED_ON_CHANNEL", ""),
				reply("WHATSAPP", "TO_APP", "46702571492"), reply("SMS", "TO_CONTACT", "46702571492"),
				optOut("WHATSAPP", "OPT_OUT_SUCCEEDED", "request"), optOut("SMS", "OPT_OUT_FAILED", "request"),
				envelope(`"contact_create_notification":{}`),
			} {
				if response := verify(t, now(body), verified); response.GetResult() != nil {
					t.Fatalf("unexpected result of %s: %v", body, response)
				}
			}
		})
		t.Run("rejections "+mode, func(t *testing.T) {
			body := report("SMS", "DELIVERED", "")
			verify(t, signed("other", time.Now(), body), unauthentic)
			verify(t, signed(secret, time.Now().Add(-25*time.Hour), body), unauthentic)
			verify(t, signed(secret, time.Now().Add(10*time.Minute), body), unauthentic)
			verify(t, signed(secret, time.Now().Add(-23*time.Hour), body), verified)
			altered := now(body)
			altered.Body = []byte(reply("SMS", "TO_APP", "46702571492"))
			verify(t, altered, unauthentic)
			nonce := now(body)
			nonce.Headers[1].Values[0] = []byte("other")
			verify(t, nonce, unauthentic)
			unsigned := now(body)
			unsigned.Headers = nil
			verify(t, unsigned, unauthentic)
			unconfigured := signed("", time.Now(), body)
			unconfigured.Credentials = nil
			verify(t, unconfigured, unauthentic)
			verify(t, now(`{"app_id":`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
		})
	}
}

func TestCheckConnection(t *testing.T) {
	appWith := func(channel string) string {
		return `{"id":"` + app + `","channel_credentials":[{"channel":"` + channel + `","static_bearer":{"claimed_identity":"x","token":"example"}}]}`
	}
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for _, tc := range []struct {
		name        string
		tokenStatus int
		status      int
		body        string
		access      v1.CheckState
		issue       v1.CheckIssue
	}{
		{"available", 200, 200, appWith("SMS"), available, 0},
		{"no SMS channel", 200, 200, appWith("WHATSAPP"), unavailable, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED},
		{"wrong key", 401, 0, "", unavailable, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS},
		{"no such app", 200, 404, `{}`, unavailable, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS},
		{"forbidden", 200, 403, `{}`, unavailable, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		{"throttled", 429, 0, "", unknown, v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		{"server failure", 200, 500, `{}`, unknown, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		{"malformed", 200, 200, `<html>`, unknown, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
	} {
		handler := answering(tc.tokenStatus, tc.status, tc.body)
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "auth.sinch.com" && (r.Method != http.MethodGet || r.URL.Path != "/v1/projects/"+project+"/apps/"+app) {
				t.Errorf("unexpected read: %s %s", r.Method, r.URL.Path)
			}
			handler(w, r)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				response, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: "sinch", SettingsVersion: 1, Credentials: credentials(),
				})
				if err != nil || response.GetAccess() != tc.access || response.GetIssue() != tc.issue {
					t.Fatalf("unexpected report: %v, %v", response, err)
				}
				if tc.access == available && response.GetAccountId() != app {
					t.Fatalf("account = %q", response.GetAccountId())
				}
			})
		}
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	integrationstest.SettingsVersions(t, registry(t, answering(200, 200, `{"message_id":"`+message+`"}`)), "sinch",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := executor.SendSMS(t.Context(), &v1.SendSMSRequest{
				ProviderId: "sinch", SettingsVersion: version, Credentials: example.Account, Settings: example.Sender,
				To: "+12025550101", Body: "Example",
			})
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
