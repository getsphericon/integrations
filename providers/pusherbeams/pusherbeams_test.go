package pusherbeams_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/pusherbeams"
)

const (
	instance      = "9c83c1b2-77ac-49c5-94c2-bfc96f9bec49"
	secretKey     = "EXAMPLESECRETKEY"
	webhookSecret = "example-webhook-secret"
	publish       = "pubid-1df0b272-910b-43f7-9271-7345036aa739"
	eventID       = "e1b9d31a-480e-43dc-ae97-93ed96576372"
	callbackURL   = "https://example.com/hooks/fixture"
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
	out := integrations.NewRegistry()
	if err := out.Register(pusherbeams.New(&http.Client{Transport: redirect{address}})); err != nil {
		t.Fatal(err)
	}
	return out
}

// executors are the adapter embedded and over gRPC, calling the handler in Beams' place.
func executors(t *testing.T, handler http.HandlerFunc) map[string]integrations.Executor {
	t.Helper()
	embedded := registry(t, handler)
	return map[string]integrations.Executor{"embedded": embedded, "remote": integrationstest.Remote(t, embedded)}
}

func noRequest(t *testing.T) http.HandlerFunc {
	return func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }
}

func sendRequest() *v1.SendMobilePushRequest {
	return &v1.SendMobilePushRequest{
		ProviderId: "pusher-beams", SettingsVersion: 1,
		Credentials: map[string]string{"instanceId": instance, "secretKey": secretKey},
		To:          "user-001", Title: "Hello", Text: "Hello, world!",
	}
}

func send(t *testing.T, executor integrations.Executor, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	t.Helper()
	return executor.(integrations.MobilePushExecutor).SendMobilePush(t.Context(), req)
}

func TestPublishedRequest(t *testing.T) {
	const link, image = "exampleapp://orders/1", "https://example.com/a.png"
	for _, tc := range []struct {
		name, link, image, want string
	}{
		{"plain", "", "", `{"users":["user-001"],` +
			`"apns":{"aps":{"alert":{"title":"Hello","body":"Hello, world!"}}},` +
			`"fcm":{"notification":{"title":"Hello","body":"Hello, world!"}}}`},
		{"link and image", link, image, `{"users":["user-001"],` +
			`"apns":{"aps":{"alert":{"title":"Hello","body":"Hello, world!"},"mutable-content":1},` +
			`"data":{"link":"` + link + `","image_url":"` + image + `"}},` +
			`"fcm":{"notification":{"title":"Hello","body":"Hello, world!","image":"` + image + `"},` +
			`"data":{"link":"` + link + `","image_url":"` + image + `"}}}`},
	} {
		var want any
		if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
			t.Fatal(err)
		}
		for mode, executor := range executors(t, func(w http.ResponseWriter, r *http.Request) {
			var got any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost ||
				r.Host != instance+".pushnotifications.pusher.com" ||
				r.URL.Path != "/publish_api/v1/instances/"+instance+"/publishes/users" ||
				r.Header.Get("Authorization") != "Bearer "+secretKey || r.Header.Get("Content-Type") != "application/json" ||
				!reflect.DeepEqual(got, want) {
				t.Errorf("unexpected publish: %s %s %s %v", r.Method, r.Host, r.URL.Path, got)
			}
			_, _ = io.WriteString(w, `{"publishId":"`+publish+`"}`)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				req := sendRequest()
				req.Link, req.ImageUrl = tc.link, tc.image
				response, err := send(t, executor, req)
				if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED || response.GetMessageId() != publish {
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
	}{
		{"not JSON", 400, `{"error":"Bad request","description":"Failed to read body as a JSON object."}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION},
		{"too large", 400, `{"error":"Bad request","description":"Request body size is too large (max 200KiB)."}`, refused, v1.FailureKind_FAILURE_KIND_CONTENT},
		{"wrong key", 401, `{"error":"Unauthorized","description":"Incorrect API Key."}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"over plan limits", 402, `{"error":"Payment Required"}`, refused, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"no instance", 404, `{"error":"Not Found","description":"Instance not found"}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		{"schema", 422, `{}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION},
		{"throttled", 429, `{}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED},
		{"undocumented", 409, `<html>`, refused, v1.FailureKind_FAILURE_KIND_UNSPECIFIED},
		{"request timeout", 408, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"server failure", 500, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"malformed acceptance", 200, `{"publishId":`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"no publish id", 200, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		{"redirect", 307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		requests := 0
		for mode, executor := range executors(t, func(w http.ResponseWriter, _ *http.Request) {
			requests++
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}) {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				before := requests
				response, err := send(t, executor, sendRequest())
				if err != nil || response.GetOutcome() != tc.outcome || response.GetFailureKind() != tc.kind || requests != before+1 {
					t.Fatalf("unexpected result: %v, %v after %d requests", response, err, requests-before)
				}
			})
		}
	}
}

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func TestTransportFailureAndEndedContext(t *testing.T) {
	adapter := pusherbeams.New(&http.Client{Transport: failing{errors.New("connection reset")}})
	response, err := adapter.SendMobilePush(t.Context(), sendRequest())
	if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED {
		t.Fatalf("unexpected result: %v, %v", response, err)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if response, err := adapter.SendMobilePush(ended, sendRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected result: %v, %v", response, err)
	}
}

func TestRefusedWithoutARequest(t *testing.T) {
	for mode, executor := range executors(t, noRequest(t)) {
		for name, change := range map[string]func(*v1.SendMobilePushRequest){
			"instance naming another host": func(r *v1.SendMobilePushRequest) { r.Credentials["instanceId"] = "example.com/" },
			"instance with a suffix":       func(r *v1.SendMobilePushRequest) { r.Credentials["instanceId"] = instance + ".example.com" },
			"instance with a newline":      func(r *v1.SendMobilePushRequest) { r.Credentials["instanceId"] = instance + "\n" },
			"no key":                       func(r *v1.SendMobilePushRequest) { delete(r.Credentials, "secretKey") },
			"key with a newline":           func(r *v1.SendMobilePushRequest) { r.Credentials["secretKey"] = "a\nb" },
		} {
			t.Run(name+" "+mode, func(t *testing.T) {
				req := sendRequest()
				change(req)
				response, err := send(t, executor, req)
				if err != nil || response.GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS {
					t.Fatalf("unexpected result: %v, %v", response, err)
				}
			})
		}
		t.Run("user id too long "+mode, func(t *testing.T) {
			req := sendRequest()
			req.To = strings.Repeat("u", 165)
			response, err := send(t, executor, req)
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetFailureKind() != v1.FailureKind_FAILURE_KIND_DESTINATION {
				t.Fatalf("unexpected result: %v, %v", response, err)
			}
		})
	}
}

// signed is a webhook as Beams signs it: the hex HMAC-SHA1 of the body.
func signed(secret, body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha1.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		ProviderId: "pusher-beams", SettingsVersion: 1, Url: callbackURL, Method: http.MethodPost,
		Credentials: map[string]string{"webhookSecret": webhookSecret},
		Headers:     []*v1.CallbackHeader{{Name: "webhook-signature", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}}},
		Body:        []byte(body),
	}
}

// body follows https://pusher.com/docs/beams/reference/webhooks/
func body(event string, at time.Time, payload string) string {
	return `{"payload":{"instance_id":"` + instance + `","publish_id":"` + publish + `",` + payload + `},` +
		`"metadata":{"created_at":"` + at.UTC().Format("2006-01-02T15:04:05-0700") + `","event_type":"` + event + `",` +
		`"event_id":"` + eventID + `","product":"beams"},"custom_data":{}}`
}

const attempt = `"users_delivered_to_gateway":["user-001"],"users_no_devices":["user-005","user-006"],` +
	`"users_gateway_failed":["user-007"]`

func TestCallbacks(t *testing.T) {
	notice := func(user string, status v1.DeliveryStatus, kind v1.FailureKind, code string) *v1.DeliveryNotice {
		return &v1.DeliveryNotice{
			EventId: eventID + "/" + user, MessageId: publish, Status: status, Destination: user, FailureKind: kind, Code: code,
		}
	}
	dropped := v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
	destination := v1.FailureKind_FAILURE_KIND_DESTINATION
	verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	for mode, executor := range executors(t, noRequest(t)) {
		verify := func(t *testing.T, req *v1.VerifyCallbackRequest, outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
			t.Helper()
			response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != outcome || response.GetSignedNonce() != "" {
				t.Fatalf("unexpected outcome: %v, %v", response, err)
			}
			return response
		}
		t.Run("notices "+mode, func(t *testing.T) {
			for _, tc := range []struct {
				event, payload string
				want           []*v1.DeliveryNotice
			}{
				{"v1.PublishToUsersAttempt", attempt, []*v1.DeliveryNotice{
					notice("user-005", dropped, destination, "users_no_devices"),
					notice("user-006", dropped, destination, "users_no_devices"),
					notice("user-007", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0, "users_gateway_failed"),
				}},
				{"v1.PublishToUsersAttempt", `"users_no_devices":["","` + strings.Repeat("a", 165) + `","user-005"]`, []*v1.DeliveryNotice{
					notice("user-005", dropped, destination, "users_no_devices"),
				}},
				{"v1.UserNotificationAcknowledgement", `"user_id":"user-001"`, []*v1.DeliveryNotice{
					notice("user-001", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0, ""),
				}},
				{"v1.UserNotificationOpen", `"user_id":"user-001"`, []*v1.DeliveryNotice{
					notice("user-001", v1.DeliveryStatus_DELIVERY_STATUS_CLICKED, 0, ""),
				}},
			} {
				got := verify(t, signed(webhookSecret, body(tc.event, time.Now(), tc.payload)), verified).GetNotices().GetNotices()
				if len(got) != len(tc.want) {
					t.Fatalf("%s: unexpected notices: %v", tc.event, got)
				}
				for i := range got {
					if got[i].String() != tc.want[i].String() {
						t.Fatalf("%s: notice = %v, want %v", tc.event, got[i], tc.want[i])
					}
				}
			}
		})
		t.Run("nothing to report "+mode, func(t *testing.T) {
			for event, payload := range map[string]string{
				"v1.PublishToUsersAttempt": `"users_delivered_to_gateway":["user-001"],"users_no_devices":[],"users_gateway_failed":[]`,
				"v1.SomethingNew":          `"user_id":"user-001"`,
			} {
				if response := verify(t, signed(webhookSecret, body(event, time.Now(), payload)), verified); response.GetResult() != nil {
					t.Fatalf("%s: unexpected result: %v", event, response)
				}
			}
		})
		t.Run("retry "+mode, func(t *testing.T) {
			verify(t, signed(webhookSecret, body("v1.PublishToUsersAttempt", time.Now().Add(-10*time.Minute), attempt)), verified)
		})
		t.Run("rejections "+mode, func(t *testing.T) {
			good := body("v1.PublishToUsersAttempt", time.Now(), attempt)
			verify(t, signed("guess", good), unauthentic)
			altered := signed(webhookSecret, good)
			altered.Body = append(altered.Body, ' ')
			verify(t, altered, unauthentic)
			unsigned := signed(webhookSecret, good)
			unsigned.Headers = nil
			verify(t, unsigned, unauthentic)
			noSecret := signed("", good)
			noSecret.Credentials = nil
			verify(t, noSecret, unauthentic)
			for _, age := range []time.Duration{-2 * time.Hour, 2 * time.Hour} {
				verify(t, signed(webhookSecret, body("v1.PublishToUsersAttempt", time.Now().Add(age), attempt)), unauthentic)
			}
			get := signed(webhookSecret, good)
			get.Method = http.MethodGet
			verify(t, get, malformed)
			verify(t, signed(webhookSecret, `{"payload":`), malformed)
			verify(t, signed(webhookSecret, `{}`), malformed)
			verify(t, signed(webhookSecret, strings.Replace(good, `"created_at":"`, `"created_at":"x`, 1)), malformed)
			verify(t, signed(webhookSecret, body("v1.UserNotificationOpen", time.Now(), `"user_id":""`)), malformed)
		})
	}
}

func TestNoConnectionCheck(t *testing.T) {
	for mode, executor := range executors(t, noRequest(t)) {
		t.Run(mode, func(t *testing.T) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: "pusher-beams", SettingsVersion: 1, Credentials: sendRequest().GetCredentials(),
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN ||
				report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("unexpected report: %v, %v", report, err)
			}
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	saved := registry(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"publishId":"`+publish+`"}`)
	})
	integrationstest.SettingsVersions(t, saved, "pusher-beams",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			response, err := send(t, executor, &v1.SendMobilePushRequest{
				ProviderId: "pusher-beams", SettingsVersion: version, Credentials: example.Account, Settings: example.Sender,
				To: "user-001", Title: "Hello", Text: "Example",
			})
			if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
				t.Fatalf("send returned %v, %v", response, err)
			}
		})
}
