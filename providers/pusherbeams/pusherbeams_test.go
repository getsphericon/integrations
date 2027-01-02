package pusherbeams_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/pusherbeams"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	instance      = "9c83c1b2-77ac-49c5-94c2-bfc96f9bec49"
	secretKey     = "EXAMPLESECRETKEY"
	webhookSecret = "example-webhook-secret"
	publish       = "pubid-1df0b272-910b-43f7-9271-7345036aa739"
	eventID       = "e1b9d31a-480e-43dc-ae97-93ed96576372"
	callbackURL   = "https://example.com/hooks/fixture"

	publishCall = "POST https://" + instance + ".pushnotifications.pusher.com/publish_api/v1/instances/" + instance + "/publishes/users"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// service gives one answer to every request in Beams' place and keeps what it was asked: a call, its key and its body
// have the same index. The host names the instance, so a call is the whole address.
type service struct {
	status int
	body   string
	// fail is set for a service that gives no answer.
	fail   func(ctx context.Context) error
	calls  []string
	keys   []string
	bodies []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.String(), ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	expected := req.Header.Get("Content-Type") == "application/json"
	if !expected {
		call = "unexpected " + call
	}
	s.calls = append(s.calls, call)
	s.keys = append(s.keys, req.Header.Get("Authorization"))
	s.bodies = append(s.bodies, body)
	if !expected {
		return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	if s.fail != nil {
		return nil, s.fail(req.Context())
	}
	return &http.Response{
		StatusCode: s.status, Header: http.Header{"Location": {"https://example.com/"}},
		Body: io.NopCloser(strings.NewReader(s.body)), Request: req,
	}, nil
}

// accepted is a service that takes every notification.
func accepted() *service {
	return &service{status: http.StatusOK, body: jsontest.Of(object{"publishId": publish})}
}

func registry(t *testing.T, s *service) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(pusherbeams.New(&http.Client{Transport: s})))
	return registry
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, make func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := make()
			embedded := registry(t, s)
			if mode == "grpc" {
				run(t, integrationstest.Remote(t, embedded), s)
				return
			}
			run(t, embedded, s)
		})
	}
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: pusherbeams.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func credentials() map[string]string {
	return map[string]string{"instanceId": instance, "secretKey": secretKey}
}

func sendRequest() *v1.SendMobilePushRequest {
	return &v1.SendMobilePushRequest{Account: account(credentials()), To: "user-001", Title: "Hello", Text: "Hello, world!"}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendMobilePushRequest) *v1.SendMobilePushResponse {
	t.Helper()
	response, err := executor.SendMobilePush(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestPublishedRequest(t *testing.T) {
	const link, image = "exampleapp://orders/1", "https://example.com/a.png"
	shown := object{"title": "Hello", "body": "Hello, world!"}
	data := object{"link": link, "image_url": image}
	for name, test := range map[string]struct {
		link, image string
		want        object
	}{
		"plain": {"", "", object{
			"users": list{"user-001"},
			"apns":  object{"aps": object{"alert": shown}},
			"fcm":   object{"notification": shown},
		}},
		"link and image": {link, image, object{
			"users": list{"user-001"},
			"apns":  object{"aps": object{"alert": shown, "mutable-content": 1}, "data": data},
			"fcm":   object{"notification": object{"title": "Hello", "body": "Hello, world!", "image": image}, "data": data},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				request.Link, request.ImageUrl = test.link, test.image
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
				assert.Equal(t, publish, response.GetMessageId())
				require.Equal(t, []string{publishCall}, s.calls)
				assert.Equal(t, []string{"Bearer " + secretKey}, s.keys)
				jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(test.want))
			})
		})
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	for name, test := range map[string]struct {
		status  int
		body    string
		outcome v1.SendOutcome
		kind    v1.FailureKind
	}{
		"not JSON":      {400, `{"error":"Bad request","description":"Failed to read body as a JSON object."}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION},
		"too large":     {400, `{"error":"Bad request","description":"Request body size is too large (max 200KiB)."}`, refused, v1.FailureKind_FAILURE_KIND_CONTENT},
		"wrong key":     {401, `{"error":"Unauthorized","description":"Incorrect API Key."}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"no instance":   {404, `{"error":"Not Found","description":"Instance not found"}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"conflict":      {409, `<html>`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"redirect":      {307, ``, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"no publish id": {200, `{}`, unconfirmed, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{status: test.status, body: test.body} }, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, sendRequest())
				assert.Equal(t, test.outcome, response.GetResult().GetOutcome())
				assert.Equal(t, test.kind, response.GetResult().GetFailureKind())
				assert.Empty(t, response.GetMessageId())
				// One call: no send is repeated, and no redirect is followed with the key.
				assert.Equal(t, []string{publishCall}, s.calls)
			})
		})
	}
}

func TestASendWithoutAnAnswerIsUnconfirmed(t *testing.T) {
	lost := func() *service { return &service{fail: func(context.Context) error { return io.ErrUnexpectedEOF }} }
	each(t, lost, func(t *testing.T, executor integrations.Executor, s *service) {
		response := send(t, executor, sendRequest())
		assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, response.GetResult().GetOutcome())
		assert.Equal(t, []string{publishCall}, s.calls)
	})
}

func TestASendWhoseContextEndsIsTheCallersError(t *testing.T) {
	each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.fail = func(request context.Context) error {
			cancel()
			// Over gRPC the end of the context takes a moment to reach the adapter.
			<-request.Done()
			return request.Err()
		}
		response, err := executor.SendMobilePush(ctx, sendRequest())
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, response)
		assert.Equal(t, []string{publishCall}, s.calls)
	})
}

func TestRefusedWithoutARequest(t *testing.T) {
	// with is a request of an account with this value in place of the good one.
	with := func(name, value string) *v1.SendMobilePushRequest {
		wrong := credentials()
		wrong[name] = value
		request := sendRequest()
		request.Account = account(wrong)
		return request
	}
	noKey := credentials()
	delete(noKey, "secretKey")
	keyless, tooLong := sendRequest(), sendRequest()
	keyless.Account = account(noKey)
	tooLong.To = strings.Repeat("u", 165)
	settings, validation := v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION
	for name, test := range map[string]struct {
		request    *v1.SendMobilePushRequest
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		"instance naming another host": {with("instanceId", "example.com/"), settings, validation},
		"instance with a suffix":       {with("instanceId", instance+".example.com"), settings, validation},
		"instance with a newline":      {with("instanceId", instance+"\n"), settings, validation},
		"no key":                       {keyless, settings, validation},
		"key with a newline":           {with("secretKey", "a\nb"), settings, validation},
		"user id too long":             {tooLong, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_DESTINATION},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, test.request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, test.diagnostic, response.GetResult().GetDiagnostic())
				assert.Equal(t, test.kind, response.GetResult().GetFailureKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}

// signed is a webhook as Beams signs it: the hex HMAC-SHA1 of the body.
func signed(secret, body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha1.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: account(map[string]string{"webhookSecret": webhookSecret}), Url: callbackURL, Method: http.MethodPost,
		Headers: []*v1.CallbackHeader{{Name: "webhook-signature", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}}},
		Body:    []byte(body),
	}
}

// webhook follows https://pusher.com/docs/beams/reference/webhooks/
func webhook(event string, at time.Time, more object) string {
	payload := object{"instance_id": instance, "publish_id": publish}
	maps.Copy(payload, more)
	return jsontest.Of(object{
		"payload": payload,
		"metadata": object{
			"created_at": at.UTC().Format("2006-01-02T15:04:05-0700"), "event_type": event, "event_id": eventID, "product": "beams",
		},
		"custom_data": object{},
	})
}

const (
	attempted    = "v1.PublishToUsersAttempt"
	acknowledged = "v1.UserNotificationAcknowledgement"
	opened       = "v1.UserNotificationOpen"
)

// attempt is what the event of an attempt says of each user.
func attempt() object {
	return object{
		"users_delivered_to_gateway": list{"user-001"}, "users_no_devices": list{"user-005", "user-006"},
		"users_gateway_failed": list{"user-007"},
	}
}

// verify gives a callback to the adapter, which asks Beams nothing about it.
func verify(t *testing.T, executor integrations.Executor, s *service, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	assert.Empty(t, response.GetSignedNonce())
	assert.Empty(t, s.calls)
	return response
}

func TestNotices(t *testing.T) {
	notice := func(user string, status v1.DeliveryStatus, kind v1.FailureKind, code string) *v1.DeliveryNotice {
		return &v1.DeliveryNotice{
			EventId: eventID + "/" + user, MessageId: publish, Status: status, Destination: user, FailureKind: kind, Code: code,
		}
	}
	dropped := func(user string) *v1.DeliveryNotice {
		return notice(user, v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, v1.FailureKind_FAILURE_KIND_DESTINATION, "users_no_devices")
	}
	failed := notice("user-007", v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0, "users_gateway_failed")
	for name, test := range map[string]struct {
		event   string
		age     time.Duration
		payload object
		want    []*v1.DeliveryNotice
	}{
		"an attempt":            {attempted, 0, attempt(), []*v1.DeliveryNotice{dropped("user-005"), dropped("user-006"), failed}},
		"an attempt sent again": {attempted, 10 * time.Minute, attempt(), []*v1.DeliveryNotice{dropped("user-005"), dropped("user-006"), failed}},
		"users that cannot be read": {
			attempted, 0, object{"users_no_devices": list{"", strings.Repeat("a", 165), "user-005"}}, []*v1.DeliveryNotice{dropped("user-005")},
		},
		"delivered": {acknowledged, 0, object{"user_id": "user-001"}, []*v1.DeliveryNotice{
			notice("user-001", v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0, ""),
		}},
		"opened": {opened, 0, object{"user_id": "user-001"}, []*v1.DeliveryNotice{
			notice("user-001", v1.DeliveryStatus_DELIVERY_STATUS_CLICKED, 0, ""),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, signed(webhookSecret, webhook(test.event, time.Now().Add(-test.age), test.payload)))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Empty(t, cmp.Diff(&v1.DeliveryNotices{Notices: test.want}, response.GetNotices(), protocmp.Transform()))
			})
		})
	}
}

func TestAnEventWithNothingToReport(t *testing.T) {
	for name, test := range map[string]struct {
		event   string
		payload object
	}{
		"handed to the gateway": {attempted, object{
			"users_delivered_to_gateway": list{"user-001"}, "users_no_devices": list{}, "users_gateway_failed": list{},
		}},
		"an unknown event": {"v1.SomethingNew", object{"user_id": "user-001"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, signed(webhookSecret, webhook(test.event, time.Now(), test.payload)))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestCallbackRefusals(t *testing.T) {
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	good := webhook(attempted, time.Now(), attempt())
	altered, unsigned, get := signed(webhookSecret, good), signed(webhookSecret, good), signed(webhookSecret, good)
	altered.Body = append(altered.Body, ' ')
	unsigned.Headers = nil
	get.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"another secret":       {signed("guess", good), unauthentic},
		"an altered body":      {altered, unauthentic},
		"no signature":         {unsigned, unauthentic},
		"too old":              {signed(webhookSecret, webhook(attempted, time.Now().Add(-2*time.Hour), attempt())), unauthentic},
		"of the future":        {signed(webhookSecret, webhook(attempted, time.Now().Add(2*time.Hour), attempt())), unauthentic},
		"get":                  {get, malformed},
		"not JSON":             {signed(webhookSecret, `{"payload":`), malformed},
		"no event type":        {signed(webhookSecret, jsontest.Edit(t, good, jsontest.Remove("/metadata/event_type"))), malformed},
		"no time":              {signed(webhookSecret, jsontest.Edit(t, good, jsontest.Remove("/metadata/created_at"))), malformed},
		"a time unreadable":    {signed(webhookSecret, jsontest.Edit(t, good, jsontest.Replace("/metadata/created_at", "yesterday"))), malformed},
		"no user that is read": {signed(webhookSecret, webhook(opened, time.Now(), object{"user_id": ""})), malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, test.request)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				// Anyone can sign with an empty key.
				request := signed("", webhook(attempted, time.Now(), attempt()))
				request.Account = account(settings)
				response := verify(t, executor, s, request)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestNoConnectionCheck(t *testing.T) {
	each(t, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(credentials())})
		require.NoError(t, err)
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, report.GetAccess())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, report.GetIssue().GetKind())
		assert.Empty(t, s.calls)
	})
}

// An account saved in each settings version the adapter reads sends and takes its callbacks.
func TestSavedSettingsVersions(t *testing.T) {
	s := accepted()
	integrationstest.SettingsVersions(t, registry(t, s), pusherbeams.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.keys, s.bodies = nil, nil, nil
			saved := account(example.Account)
			saved.SettingsVersion = version
			received := signed(example.Account["webhookSecret"], webhook(attempted, time.Now(), attempt()))
			received.Account = saved
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, verify(t, executor, s, received).GetOutcome())

			request := sendRequest()
			request.Account, request.Settings = saved, example.Sender
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, send(t, executor, request).GetResult().GetOutcome())
			assert.Equal(t, []string{strings.ReplaceAll(publishCall, instance, example.Account["instanceId"])}, s.calls)
			assert.Equal(t, []string{"Bearer " + example.Account["secretKey"]}, s.keys)
		})
}
