package onesignal_test

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/onesignal"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	appID   = "5eb5a37e-b458-11e3-ac11-000c2940e62c"
	apiKey  = "os_v2_app_example"
	token   = "example-webhook-token"
	message = "b98881cc-1e94-4366-bbd9-db8f3429292b"
	eventID = "7d4b3c2a-1f0e-4d9c-8b7a-6e5f4d3c2b1a"

	sendCall = "POST /notifications?c=push"
	readCall = "GET /apps/" + appID + "?view=config"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// service gives one answer to every request in OneSignal's place and keeps what it was asked: a call and its body have
// the same index.
type service struct {
	status int
	body   string
	calls  []string
	bodies []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.RequestURI(), ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	expected := req.URL.Scheme == "https" && req.URL.Host == "api.onesignal.com" && req.Header.Get("Authorization") == "Key "+apiKey
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	s.calls = append(s.calls, call)
	s.bodies = append(s.bodies, body)
	if !expected {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	return &http.Response{
		StatusCode: s.status, Header: http.Header{"Location": {"https://example.com/"}, "Retry-After": {"30"}},
		Body: io.NopCloser(strings.NewReader(s.body)), Request: req,
	}, nil
}

// accepted is the answer to a message that OneSignal takes.
var accepted = jsontest.Of(object{"id": message, "external_id": nil})

func registry(t *testing.T, s *service) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(onesignal.New(&http.Client{Transport: s})))
	return registry
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own that gives this answer.
func each(t *testing.T, status int, body string, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{status: status, body: body}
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
	return &v1.Account{ProviderId: onesignal.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

func credentials() map[string]string {
	return map[string]string{"appId": appID, "apiKey": apiKey, "webhookToken": token}
}

func sendRequest() *v1.SendMobilePushRequest {
	return &v1.SendMobilePushRequest{Account: account(credentials()), To: "customer-1", Title: "Title", Text: "Text"}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendMobilePushRequest) *v1.SendMobilePushResponse {
	t.Helper()
	response, err := executor.SendMobilePush(t.Context(), request)
	require.NoError(t, err)
	return response
}

func TestSendRequest(t *testing.T) {
	const image = "https://example.com/a.png"
	notification := func(more object) string {
		fields := object{
			"app_id": appID, "target_channel": "push",
			"include_aliases": object{"external_id": list{"customer-1"}},
			"isIos":           true, "isAndroid": true, "isHuawei": true, "isAdm": true,
			"headings": object{"en": "Title"}, "contents": object{"en": "Text"},
		}
		maps.Copy(fields, more)
		return jsontest.Of(fields)
	}
	for name, test := range map[string]struct {
		title, text, link, image string
		want                     string
	}{
		"plain": {title: "Title", text: "Text", want: notification(nil)},
		"https link and image": {
			title: "Title", text: "Text", link: "https://example.com/orders/1", image: image,
			want: notification(object{"url": "https://example.com/orders/1", "big_picture": image, "ios_attachments": object{"id": image}}),
		},
		"deep link": {
			title: "Title", text: "Text", link: "exampleapp://orders/1",
			want: notification(object{"app_url": "exampleapp://orders/1"}),
		},
		"literal Liquid": {
			title: "{{ first_name }}", text: "a {% endraw %} {{b}} {", link: "https://example.com/{{id}}",
			image: "https://example.com/{{x}}.png",
			want: notification(object{
				"headings":        object{"en": `{{ "{" }}{{ "{" }} first_name }}`},
				"contents":        object{"en": `a {{ "{" }}% endraw %} {{ "{" }}{{ "{" }}b}} {{ "{" }}`},
				"url":             "https://example.com/%7B%7Bid%7D%7D",
				"big_picture":     "https://example.com/%7B%7Bx%7D%7D.png",
				"ios_attachments": object{"id": "https://example.com/%7B%7Bx%7D%7D.png"},
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.StatusOK, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				request := sendRequest()
				request.Title, request.Text, request.Link, request.ImageUrl = test.title, test.text, test.link, test.image
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
				assert.Equal(t, message, response.GetMessageId())
				require.Equal(t, []string{sendCall}, s.calls)
				jsontest.Same(t, []byte(s.bodies[0]), test.want)
			})
		})
	}
}

func TestSendAnswers(t *testing.T) {
	refused, unconfirmed := v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
	destination, unclassified := v1.FailureKind_FAILURE_KIND_DESTINATION, v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	ambiguous := v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	unreachable := v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE
	other, unexpected := v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
	invalid := v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE
	someInvalid := jsontest.Of(object{"id": message, "errors": object{"invalid_aliases": object{"external_id": list{"customer-1"}}}})
	for name, test := range map[string]struct {
		status     int
		body       string
		outcome    v1.SendOutcome
		kind       v1.FailureKind
		diagnostic v1.Diagnostic
		retry      int64
		id         string
	}{
		"not subscribed":       {200, `{"id":"","errors":["All included players are not subscribed"]}`, refused, destination, unreachable, 0, ""},
		"invalid alias":        {200, `{"id":"","errors":{"invalid_aliases":{"external_id":["customer-1"]}}}`, refused, destination, unreachable, 0, ""},
		"another reason":       {200, `{"id":"","errors":["Sending disabled"]}`, refused, unclassified, other, 0, ""},
		"empty id alone":       {200, `{"id":""}`, refused, unclassified, other, 0, ""},
		"some aliases invalid": {200, someInvalid, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, 0, 0, 0, message},
		"malformed request":    {400, `{"errors":["Message Notifications must have English language content"]}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, other, 30, ""},
		"refused key":          {401, `{"errors":["Access denied."]}`, refused, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, 30, ""},
		"not on the plan":      {403, `{"errors":["This API is not available for applications on your plan."]}`, refused, v1.FailureKind_FAILURE_KIND_PERMISSION, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, 30, ""},
		"unknown app":          {404, `{}`, refused, v1.FailureKind_FAILURE_KIND_VALIDATION, other, 30, ""},
		"throttled":            {429, `{"errors":["API rate limit exceeded"]}`, refused, v1.FailureKind_FAILURE_KIND_THROTTLED, v1.Diagnostic_DIAGNOSTIC_THROTTLED, 30, ""},
		"unknown status":       {418, `<html>`, refused, unclassified, other, 30, ""},
		"conflict":             {409, `{}`, unconfirmed, ambiguous, unexpected, 0, ""},
		"server failure":       {503, `{}`, unconfirmed, ambiguous, unexpected, 0, ""},
		"no id":                {200, `{}`, unconfirmed, ambiguous, invalid, 0, ""},
		"malformed acceptance": {200, `{"id":`, unconfirmed, ambiguous, invalid, 0, ""},
		"redirect":             {307, ``, unconfirmed, ambiguous, unexpected, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.status, test.body, func(t *testing.T, executor integrations.Executor, s *service) {
				response := send(t, executor, sendRequest())
				assert.Equal(t, test.outcome, response.GetResult().GetOutcome())
				assert.Equal(t, test.kind, response.GetResult().GetFailureKind())
				assert.Equal(t, test.diagnostic, response.GetResult().GetDiagnostic())
				assert.Equal(t, test.retry, response.GetResult().GetRetryAfter().GetSeconds())
				assert.Equal(t, test.id, response.GetMessageId())
				// One call: no send is repeated, and no redirect is followed with the key.
				assert.Equal(t, []string{sendCall}, s.calls)
			})
		})
	}
}

func TestBadAccountIsRefusedWithoutARequest(t *testing.T) {
	for name, value := range map[string]string{"appId": "../apps", "apiKey": "key\nX: y"} {
		t.Run(name, func(t *testing.T) {
			each(t, http.StatusOK, accepted, func(t *testing.T, executor integrations.Executor, s *service) {
				wrong := credentials()
				wrong[name] = value
				request := sendRequest()
				request.Account = account(wrong)
				response := send(t, executor, request)
				assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_REFUSED, response.GetResult().GetOutcome())
				assert.Equal(t, v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, response.GetResult().GetDiagnostic())
				assert.Empty(t, s.calls)
			})
		})
	}
}

// event is an event as the prescribed template renders it.
func event(kind, messageID string) string {
	return jsontest.Of(object{"kind": kind, "id": eventID, "message_id": messageID, "external_id": "customer-1"})
}

func callback(body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: account(map[string]string{"webhookToken": token}), Url: "https://example.com/hooks/fixture", Method: http.MethodPost,
		Headers: authorization("Bearer " + token), Body: []byte(body),
	}
}

func authorization(value string) []*v1.CallbackHeader {
	return []*v1.CallbackHeader{{Name: "authorization", Values: [][]byte{[]byte(value)}}}
}

// verify gives a callback to the adapter, which asks OneSignal nothing about it.
func verify(t *testing.T, executor integrations.Executor, s *service, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	assert.Empty(t, s.calls)
	return response
}

func TestEvents(t *testing.T) {
	for kind, test := range map[string]struct {
		status v1.DeliveryStatus
		reason v1.FailureKind
	}{
		"message.push.received":     {v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0},
		"message.push.clicked":      {v1.DeliveryStatus_DELIVERY_STATUS_CLICKED, 0},
		"message.push.failed":       {v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, 0},
		"message.push.unsubscribed": {v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, v1.FailureKind_FAILURE_KIND_DESTINATION},
	} {
		t.Run(kind, func(t *testing.T) {
			each(t, http.StatusOK, `{}`, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(event(kind, message)))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				assert.Empty(t, cmp.Diff(&v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{{
					EventId: eventID, MessageId: message, Destination: "customer-1", Status: test.status, FailureKind: test.reason,
				}}}, response.GetNotices(), protocmp.Transform()))
			})
		})
	}
}

func TestAnEventWithNothingToActOn(t *testing.T) {
	for name, body := range map[string]string{
		"sent":                 event("message.push.sent", message),
		"of an e-mail":         event("message.email.opened", message),
		"without a message id": event("message.push.clicked", ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.StatusOK, `{}`, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, callback(body))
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
	clicked := event("message.push.clicked", message)
	forged, bare, get := callback(clicked), callback(clicked), callback(clicked)
	forged.Headers = authorization("Bearer another-webhook-token")
	bare.Headers = nil
	get.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"another token": {forged, unauthentic},
		"no token":      {bare, unauthentic},
		"get":           {get, malformed},
		"not JSON":      {callback(`{"kind":`), malformed},
		"no kind":       {callback(jsontest.Edit(t, clicked, jsontest.Remove("/kind"))), malformed},
		"no event id":   {callback(jsontest.Edit(t, clicked, jsontest.Remove("/id"))), malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.StatusOK, `{}`, func(t *testing.T, executor integrations.Executor, s *service) {
				response := verify(t, executor, s, test.request)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty token": {"webhookToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, http.StatusOK, `{}`, func(t *testing.T, executor integrations.Executor, s *service) {
				request := callback(event("message.push.received", message))
				request.Account, request.Headers = account(settings), authorization("Bearer ")
				response := verify(t, executor, s, request)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetResult())
			})
		})
	}
}

func TestSetupPrescribesTheEventBody(t *testing.T) {
	sections := onesignal.New(nil).Manifest.GetSetupSections()
	require.NotEmpty(t, sections)
	_, template, _ := strings.Cut(sections[len(sections)-1].GetBody(), "\n")
	var fields map[string]string
	require.NoError(t, json.Unmarshal([]byte(template), &fields))
	assert.Equal(t, map[string]string{
		"kind": "{{ event.kind }}", "id": "{{ event.id }}", "message_id": "{{ message.id }}", "external_id": "{{ event.external_id }}",
	}, fields)
}

func check(t *testing.T, executor integrations.Executor, account *v1.Account) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account})
	require.NoError(t, err)
	return report
}

func TestCheckConnection(t *testing.T) {
	app := jsontest.Of(object{"id": appID, "name": "Example", "gcm_key": "secret"})
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		status  int
		body    string
		access  v1.CheckState
		issue   v1.IssueKind
		account string
	}{
		"available":          {200, app, available, 0, appID},
		"refused key":        {401, `{}`, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ""},
		"unknown app":        {404, `{}`, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ""},
		"missing permission": {403, `{}`, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ""},
		"throttled":          {429, `{}`, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, ""},
		"server failure":     {500, `{}`, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, ""},
		"malformed":          {200, `<html>`, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.status, test.body, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, account(credentials()))
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.Equal(t, test.account, report.GetAccountId())
				assert.Equal(t, []string{readCall}, s.calls)
			})
		})
	}
}

// An account saved in each settings version the adapter reads sends and takes its callbacks.
func TestSavedSettingsVersions(t *testing.T) {
	s := &service{status: http.StatusOK, body: accepted}
	integrationstest.SettingsVersions(t, registry(t, s), onesignal.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.bodies = nil, nil
			saved := account(example.Account)
			saved.SettingsVersion = version
			received := callback(event("message.push.received", message))
			received.Account, received.Headers = saved, authorization("Bearer "+example.Account["webhookToken"])
			assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, verify(t, executor, s, received).GetOutcome())

			// The service takes the saved key alone.
			require.Equal(t, apiKey, example.Account["apiKey"])
			request := sendRequest()
			request.Account, request.Settings = saved, example.Sender
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, send(t, executor, request).GetResult().GetOutcome())
			require.Equal(t, []string{sendCall}, s.calls)
			var sent struct {
				AppID string `json:"app_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(s.bodies[0]), &sent))
			assert.Equal(t, example.Account["appId"], sent.AppID)
		})
}
