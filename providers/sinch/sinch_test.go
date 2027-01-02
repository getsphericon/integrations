package sinch_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/sinch"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	project = "c36f3d3d-1513-4edd-ae42-11995557ff61"
	app     = "01EB37HMH1M6SV18BSNS3G135H"
	message = "01EQ8235TD19N21XQTH12B145D"
	secret  = "example-webhook-secret"
	token   = `{"access_token":"example-token","token_type":"Bearer","expires_in":3600}`

	tokenCall = "POST https://auth.sinch.com/oauth2/token"
	sendCall  = "POST https://eu.conversation.api.sinch.com/v1/projects/" + project + "/messages:send"
	appCall   = "GET https://eu.conversation.api.sinch.com/v1/projects/" + project + "/apps/" + app
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// credentials are those of the account with changes.
func credentials(changes map[string]string) map[string]string {
	all := map[string]string{
		"region": "eu", "projectId": project, "appId": app, "keyId": "key", "keySecret": "key-secret", "webhookSecret": secret,
	}
	maps.Copy(all, changes)
	return all
}

// service gives a token to the access key and answers the request that uses it, in Sinch's place.
type service struct {
	tokenStatus int
	status      int
	body        string
	// keyID and keySecret are the access key of the account.
	keyID, keySecret string
	calls            []string
	bodies           []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	id, key, _ := req.BasicAuth()
	status, body := s.status, s.body
	switch {
	case req.URL.Scheme == "https" && req.URL.Host == "auth.sinch.com" && id == s.keyID && key == s.keySecret:
		status, body = s.tokenStatus, token
	case req.URL.Scheme == "https" && req.URL.Host == "eu.conversation.api.sinch.com" && req.Header.Get("Authorization") == "Bearer example-token":
	default:
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.String())
	if req.Body != nil {
		sent, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(sent))
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}, "Location": {"https://example.com/"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, tokenStatus, status int, body string, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{tokenStatus: tokenStatus, status: status, body: body, keyID: "key", keySecret: "key-secret"}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(sinch.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// silently is each for a test in which Sinch must be asked nothing.
func silently(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	each(t, http.StatusOK, http.StatusOK, `{}`, func(t *testing.T, executor integrations.Executor, s *service) {
		run(t, executor)
		assert.Empty(t, s.calls)
	})
}

func sendRequest() *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account:  &v1.Account{ProviderId: sinch.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials(nil))},
		Settings: map[string]string{"from": "Example"},
		To:       "+12025550101", Body: "Example", DeliveryCallbackUrl: "https://example.com/hooks/fixture",
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

// accepted is Sinch's answer to a message it took.
func accepted() string {
	return jsontest.Of(object{"message_id": message, "accepted_time": "2020-11-17T15:00:00Z"})
}

// sent checks that a token was asked for and one message sent with it, from this sender.
func sent(t *testing.T, s *service, from string) {
	t.Helper()
	require.Equal(t, []string{tokenCall, sendCall}, s.calls)
	require.Len(t, s.bodies, 2)
	form, err := url.ParseQuery(s.bodies[0])
	require.NoError(t, err)
	assert.Equal(t, url.Values{"grant_type": {"client_credentials"}}, form)
	jsontest.Same(t, []byte(s.bodies[1]), jsontest.Of(object{
		"app_id":                 app,
		"recipient":              object{"identified_by": object{"channel_identities": list{object{"channel": "SMS", "identity": "+12025550101"}}}},
		"message":                object{"text_message": object{"text": "Example"}},
		"channel_priority_order": list{"SMS"},
		"channel_properties":     object{"SMS_SENDER": from},
	}))
}

func TestSendRequest(t *testing.T) {
	each(t, 200, 200, accepted(), func(t *testing.T, executor integrations.Executor, s *service) {
		want := &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: message}
		assert.Empty(t, cmp.Diff(want, send(t, executor, sendRequest()), protocmp.Transform()))
		sent(t, s, "Example")
	})
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	const (
		refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED

		authentication = v1.FailureKind_FAILURE_KIND_AUTHENTICATION
		permission     = v1.FailureKind_FAILURE_KIND_PERMISSION
		throttled      = v1.FailureKind_FAILURE_KIND_THROTTLED
		ambiguous      = v1.FailureKind_FAILURE_KIND_AMBIGUOUS

		transport  = v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE
		unexpected = v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
		unreadable = v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE
	)
	for name, test := range map[string]struct {
		tokenStatus int
		// status is zero when no token came to send with.
		status     int
		body       string
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		"wrong key":             {401, 0, "", refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, authentication},
		"wrong key, by 400":     {400, 0, "", refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, authentication},
		"key not allowed":       {403, 0, "", refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, permission},
		"token throttled":       {429, 0, "", refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, throttled},
		"token failure":         {503, 0, "", refused, transport, 0},
		"token redirect":        {307, 0, "", refused, transport, 0},
		"validation":            {200, 400, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_VALIDATION},
		"refused token":         {200, 401, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, authentication},
		"balance":               {200, 402, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"forbidden":             {200, 403, `{"error":{"code":403,"status":"UNAUTHORIZED"}}`, refused, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, permission},
		"throttled":             {200, 429, `{}`, refused, v1.Diagnostic_DIAGNOSTIC_THROTTLED, throttled},
		"unexplained":           {200, 404, `<html>`, refused, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, 0},
		"request timeout":       {200, 408, ``, unconfirmed, unexpected, ambiguous},
		"server failure":        {200, 500, `{}`, unconfirmed, unexpected, ambiguous},
		"acceptance without id": {200, 200, `{}`, unconfirmed, unreadable, ambiguous},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.tokenStatus, test.status, test.body, func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: test.outcome, Diagnostic: test.diagnostic, FailureKind: test.kind}}
				assert.Empty(t, cmp.Diff(want, send(t, executor, sendRequest()), protocmp.Transform()))
				calls := []string{tokenCall}
				if test.status != 0 {
					calls = append(calls, sendCall)
				}
				assert.Equal(t, calls, s.calls)
			})
		})
	}
}

func TestBadSettingsAreRefusedWithoutARequest(t *testing.T) {
	for name, value := range map[string]string{"region": "example.com/", "projectId": "../other", "keyId": "a:b"} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := sendRequest()
				request.Account.Access = integrations.ByCredentials(credentials(map[string]string{name: value}))
				want := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS,
					FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
				}}
				assert.Empty(t, cmp.Diff(want, send(t, executor, request), protocmp.Transform()))
			})
		})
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
		Account: &v1.Account{
			ProviderId: sinch.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"webhookSecret": secret}),
		},
		Url: "https://example.com/hooks/fixture", Method: http.MethodPost,
		Headers: []*v1.CallbackHeader{
			header("x-sinch-webhook-signature", base64.StdEncoding.EncodeToString(mac.Sum(nil))),
			header("x-sinch-webhook-signature-nonce", "nonce"),
			header("x-sinch-webhook-signature-timestamp", timestamp),
		},
		Body: []byte(body),
	}
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

// verified is the answer to an authentic callback that tells these events.
func verified(events *v1.SMSEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, Result: &v1.VerifyCallbackResponse_Sms{Sms: events},
	}
}

func updated(update *v1.SMSUpdate) *v1.VerifyCallbackResponse {
	return verified(&v1.SMSEvents{Updates: []*v1.SMSUpdate{update}})
}

func notified(notice *v1.DeliveryNotice) *v1.VerifyCallbackResponse {
	return verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{notice}})
}

// The payloads follow https://developers.sinch.com/docs/conversation/callbacks
func envelope(name string, event object) string {
	return jsontest.Of(object{
		"app_id": app, "accepted_time": "2020-11-17T16:05:45Z", "event_time": "2020-11-17T16:05:45Z", "project_id": project, name: event,
	})
}

func report(channel, status, reason string) string {
	return envelope("message_delivery_report", object{
		"message_id": message, "conversation_id": "", "status": status,
		"channel_identity": object{"channel": channel, "identity": "46702571492", "app_id": ""}, "contact_id": "",
		"reason": object{"code": reason, "description": "Example"}, "metadata": "", "processing_mode": "DISPATCH",
	})
}

// arrived is what the report of a delivered SMS tells.
func arrived() *v1.VerifyCallbackResponse {
	return notified(&v1.DeliveryNotice{
		EventId: message + "/DELIVERED", MessageId: message, Destination: "+46702571492", Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	})
}

func reply(channel, direction, identity string) string {
	return envelope("message", object{
		"id": message, "direction": direction, "contact_message": object{"text_message": object{"text": "STOP"}},
		"channel_identity": object{"channel": channel, "identity": identity, "app_id": ""}, "sender_id": "12025550102",
	})
}

func optOut(channel, status, request string) string {
	return envelope("opt_out_notification", object{
		"request_id": request, "contact_id": "", "channel": channel, "identity": "46702571492", "status": status,
	})
}

func TestDeliveryReports(t *testing.T) {
	const undelivered = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for name, test := range map[string]struct {
		status, reason string
		want           *v1.VerifyCallbackResponse
	}{
		"delivered": {"DELIVERED", "", arrived()},
		"not reachable": {"FAILED", "RECIPIENT_NOT_REACHABLE", notified(&v1.DeliveryNotice{
			EventId: message + "/FAILED", MessageId: message, Destination: "+46702571492", Status: undelivered,
			FailureKind: v1.FailureKind_FAILURE_KIND_DESTINATION, Code: "RECIPIENT_NOT_REACHABLE",
		})},
		"not opted in": {"FAILED", "RECIPIENT_NOT_OPTED_IN", notified(&v1.DeliveryNotice{
			EventId: message + "/FAILED", MessageId: message, Destination: "+46702571492", Status: undelivered, Code: "RECIPIENT_NOT_OPTED_IN",
		})},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				got := verify(t, executor, signed(secret, time.Now(), report("SMS", test.status, test.reason)))
				assert.Empty(t, cmp.Diff(test.want, got, protocmp.Transform()))
			})
		})
	}
}

func TestReplies(t *testing.T) {
	for _, identity := range []string{"46702571492", "+46702571492"} {
		t.Run(identity, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				// The text is not read for an opt-out here.
				want := updated(&v1.SMSUpdate{EventId: message, MessageId: message, Destination: "+46702571492", Text: "STOP"})
				got := verify(t, executor, signed(secret, time.Now(), reply("SMS", "TO_APP", identity)))
				assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
			})
		})
	}
}

func TestOptOuts(t *testing.T) {
	t.Run("with a request id", func(t *testing.T) {
		silently(t, func(t *testing.T, executor integrations.Executor) {
			want := updated(&v1.SMSUpdate{EventId: "opt-out/request", Destination: "+46702571492", OptedOut: true})
			got := verify(t, executor, signed(secret, time.Now(), optOut("SMS", "OPT_OUT_SUCCEEDED", "request")))
			assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
		})
	})
	t.Run("without a request id", func(t *testing.T) {
		body := optOut("SMS", "OPT_OUT_SUCCEEDED", "")
		silently(t, func(t *testing.T, executor integrations.Executor) {
			idOf := func(body, destination string) string {
				got := verify(t, executor, signed(secret, time.Now(), body))
				want := updated(&v1.SMSUpdate{Destination: destination, OptedOut: true})
				require.Empty(t, cmp.Diff(want, got, protocmp.Transform(), protocmp.IgnoreFields(&v1.SMSUpdate{}, "event_id")))
				return got.GetSms().GetUpdates()[0].GetEventId()
			}
			id := idOf(body, "+46702571492")
			assert.NotEmpty(t, id)
			assert.NotContains(t, id, "46702571492")
			assert.Equal(t, id, idOf(body, "+46702571492"), "a retry is the same event")
			assert.NotEqual(t, id, idOf(jsontest.Edit(t, body, jsontest.Replace("/event_time", "2020-11-18T16:05:45Z")), "+46702571492"))
			assert.NotEqual(t, id, idOf(jsontest.Edit(t, body, jsontest.Replace("/opt_out_notification/identity", "46702571493")), "+46702571493"))
		})
	})
}

func TestEventsThatTellNothing(t *testing.T) {
	for name, body := range map[string]string{
		"a report of another channel":   report("WHATSAPP", "DELIVERED", ""),
		"a report that is not final":    report("SMS", "QUEUED_ON_CHANNEL", ""),
		"a reply on another channel":    reply("WHATSAPP", "TO_APP", "46702571492"),
		"a message to the person":       reply("SMS", "TO_CONTACT", "46702571492"),
		"an opt-out of another channel": optOut("WHATSAPP", "OPT_OUT_SUCCEEDED", "request"),
		"an opt-out that failed":        optOut("SMS", "OPT_OUT_FAILED", "request"),
		"another event":                 envelope("contact_create_notification", object{}),
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(secret, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	unauthentic := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	for name, test := range map[string]struct {
		key    string
		age    time.Duration
		change func(*v1.VerifyCallbackRequest)
		want   *v1.VerifyCallbackResponse
	}{
		"a late retry":    {key: secret, age: 23 * time.Hour, want: arrived()},
		"another secret":  {key: "other", want: unauthentic},
		"too old":         {key: secret, age: 25 * time.Hour, want: unauthentic},
		"from the future": {key: secret, age: -10 * time.Minute, want: unauthentic},
		"another body": {key: secret, change: func(r *v1.VerifyCallbackRequest) {
			r.Body = []byte(reply("SMS", "TO_APP", "46702571492"))
		}, want: unauthentic},
		"another nonce": {key: secret, change: func(r *v1.VerifyCallbackRequest) {
			r.Headers[1].Values = [][]byte{[]byte("other")}
		}, want: unauthentic},
		"unsigned": {key: secret, change: func(r *v1.VerifyCallbackRequest) { r.Headers = nil }, want: unauthentic},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(test.key, time.Now().Add(-test.age), report("SMS", "DELIVERED", ""))
				if test.change != nil {
					test.change(request)
				}
				assert.Empty(t, cmp.Diff(test.want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, credentials := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				// Anyone can sign with an empty key.
				request := signed("", time.Now(), report("SMS", "DELIVERED", ""))
				request.Account.Access = integrations.ByCredentials(credentials)
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"cut off":                `{"app_id":`,
		"no app":                 jsontest.Edit(t, report("SMS", "DELIVERED", ""), jsontest.Remove("/app_id")),
		"a report without an id": jsontest.Edit(t, report("SMS", "DELIVERED", ""), jsontest.Remove("/message_delivery_report/message_id")),
		"a reply of nobody":      reply("SMS", "TO_APP", ""),
		"an opt-out of nobody": jsontest.Edit(t, optOut("SMS", "OPT_OUT_SUCCEEDED", "request"),
			jsontest.Remove("/opt_out_notification/identity")),
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(secret, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func TestCheckConnection(t *testing.T) {
	appWith := func(channel string) string {
		return jsontest.Of(object{"id": app, "channel_credentials": list{
			object{"channel": channel, "static_bearer": object{"claimed_identity": "x", "token": "example"}},
		}})
	}
	failed := func(access v1.CheckState, kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access, Issue: &v1.Issue{Kind: kind}}
	}
	const unavailable, unknown = v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		tokenStatus int
		// status is zero when no token came to read with.
		status int
		body   string
		want   *v1.CheckConnectionResponse
	}{
		"available": {200, 200, appWith("SMS"), &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: app,
			Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: unknown}},
		}},
		"no SMS channel":    {200, 200, appWith("WHATSAPP"), failed(unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)},
		"wrong key":         {401, 0, "", failed(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"wrong key, by 400": {400, 0, "", failed(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"no such app":       {200, 404, `{}`, failed(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"forbidden":         {200, 403, `{}`, failed(unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"throttled":         {429, 0, "", failed(unknown, v1.IssueKind_ISSUE_KIND_THROTTLED)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.tokenStatus, test.status, test.body, func(t *testing.T, executor integrations.Executor, s *service) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: sinch.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials(nil))},
				})
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(test.want, report, protocmp.Transform()))
				calls := []string{tokenCall}
				if test.status != 0 {
					calls = append(calls, appCall)
				}
				assert.Equal(t, calls, s.calls)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	s := &service{tokenStatus: 200, status: 200, body: accepted(), keyID: "example-key-id", keySecret: "example-key-secret"}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(sinch.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, sinch.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.bodies = nil, nil
			saved := &v1.Account{ProviderId: sinch.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
			response := send(t, executor, &v1.SendSMSRequest{Account: saved, Settings: example.Sender, To: "+12025550101", Body: "Example"})
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			sent(t, s, "+12025550102")

			request := signed(secret, time.Now(), report("SMS", "DELIVERED", ""))
			request.Account = saved
			assert.Empty(t, cmp.Diff(arrived(), verify(t, executor, request), protocmp.Transform()))
		})
}
