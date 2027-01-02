package infobip_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/infobip"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	baseURL     = "example.api.infobip.com"
	apiKey      = "example-key"
	secret      = "example-secret"
	message     = "2250be2d4219-3af1-78856-aabe-1362af1edfd2"
	callbackURL = "https://example.com/hooks/fixture"

	smsCall     = "POST https://example.api.infobip.com/sms/3/messages"
	balanceCall = "GET https://example.api.infobip.com/account/1/balance"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status int
	body   string
}

// service answers every request in Infobip's place and keeps what it was asked.
type service struct {
	reply  reply
	calls  []string
	bodies []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != baseURL || req.Header.Get("Authorization") != "App "+apiKey {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.String())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	return &http.Response{
		StatusCode: s.reply.status, Header: http.Header{"Content-Type": {"application/json"}, "Location": {"https://example.com/"}},
		Body: io.NopCloser(strings.NewReader(s.reply.body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, answer reply, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{reply: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(infobip.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// silently is each for a test in which Infobip must be asked nothing.
func silently(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	each(t, reply{status: http.StatusOK, body: `{}`}, func(t *testing.T, executor integrations.Executor, s *service) {
		run(t, executor)
		assert.Empty(t, s.calls)
	})
}

func account(base string) *v1.Account {
	return &v1.Account{
		ProviderId: infobip.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"baseUrl": base, "apiKey": apiKey}),
	}
}

func sendRequest(base string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account: account(base), Settings: map[string]string{"from": "+12025550102"}, To: "+12025550101", Body: "Example",
		DeliveryCallbackUrl: callbackURL,
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

// accepted is Infobip's answer to a message it took.
func accepted() reply {
	return reply{http.StatusOK, jsontest.Of(object{"bulkId": "BULK-ID-123-xyz", "messages": list{object{
		"messageId": message, "destination": "12025550101",
		"status": object{"groupId": 1, "groupName": "PENDING", "id": 26, "name": "PENDING_ACCEPTED"},
	}}})}
}

func TestSend(t *testing.T) {
	each(t, accepted(), func(t *testing.T, executor integrations.Executor, s *service) {
		want := &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: message}
		assert.Empty(t, cmp.Diff(want, send(t, executor, sendRequest(baseURL)), protocmp.Transform()))
		assert.Equal(t, []string{smsCall}, s.calls)
		require.Len(t, s.bodies, 1)
		jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{"messages": list{object{
			"sender": "12025550102", "destinations": list{object{"to": "12025550101"}}, "content": object{"text": "Example"},
			"webhooks": object{"delivery": object{"url": callbackURL}, "contentType": "application/json"},
		}}}))
	})
}

// rejected is Infobip's answer to a message it refused.
func rejected(id int, name string) string {
	return jsontest.Of(object{"messages": list{object{"messageId": message, "status": object{"groupName": "REJECTED", "id": id, "name": name}}}})
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	const (
		refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		// FORBIDDEN and THROTTLED make the caller hold the whole sender, so what concerns one recipient has neither.
		oneMessage  = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
		destination = v1.FailureKind_FAILURE_KIND_DESTINATION
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	)
	for name, test := range map[string]struct {
		status     int
		body       string
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
		code       int32
	}{
		"no credit": {200, rejected(12, "REJECTED_NOT_ENOUGH_CREDITS"), refused,
			v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA, 12},
		"block list":      {200, rejected(14, "REJECTED_DESTINATION_BLOCKLISTED"), refused, oneMessage, destination, 14},
		"network":         {200, rejected(6, "REJECTED_NETWORK"), refused, oneMessage, destination, 6},
		"test account":    {200, rejected(18, "REJECTED_DESTINATION_NOT_REGISTERED"), refused, oneMessage, destination, 18},
		"flooding filter": {200, rejected(20, "REJECTED_FLOODING_FILTER"), refused, oneMessage, destination, 20},
		"no route":        {200, rejected(19, "REJECTED_ROUTE_NOT_AVAILABLE"), refused, oneMessage, 0, 19},
		"unknown status":  {200, rejected(999, "REJECTED_SOMETHING_NEW"), refused, oneMessage, 0, 999},
		"refused credential": {401, `{"errorCode":"E401"}`, refused,
			v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 0},
		"server failure": {500, `{"errorCode":"E500"}`, unconfirmed, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS, ambiguous, 0},
		"acceptance without an ID": {200, `{"messages":[{"status":{"groupName":"PENDING"}}]}`, unconfirmed,
			v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, ambiguous, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{test.status, test.body}, func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: test.outcome, Diagnostic: test.diagnostic, FailureKind: test.kind, ErrorCode: test.code,
				}}
				assert.Empty(t, cmp.Diff(want, send(t, executor, sendRequest(baseURL)), protocmp.Transform()))
				assert.Equal(t, []string{smsCall}, s.calls)
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, base string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(base)})
	require.NoError(t, err)
	return report
}

func TestAPIKeyGoesOnlyToInfobip(t *testing.T) {
	for _, base := range []string{
		"example.com", "api.infobip.com", "example.api.infobip.com.example.com", "example.com/.api.infobip.com",
		"example.com?.api.infobip.com", "example.com#.api.infobip.com", "user@example.api.infobip.com",
		"example.api.infobip.com:8443", "http://example.api.infobip.com", "example.api.infobip.com/path",
		"a.example.api.infobip.com", "example.apiinfobip.com", "127.0.0.1",
		// One account must have one spelling.
		"https://example.api.infobip.com", "Example.api.infobip.com", "example.api.infobip.com/",
	} {
		t.Run(base, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				refused := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS,
					FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
				}}
				assert.Empty(t, cmp.Diff(refused, send(t, executor, sendRequest(base)), protocmp.Transform()))
				unavailable := &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
				}
				assert.Empty(t, cmp.Diff(unavailable, check(t, executor, base), protocmp.Transform()))
			})
		})
	}
}

func digest(key, body string) []byte {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(body))
	return mac.Sum(nil)
}

func callback(body, signature string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{
			ProviderId: infobip.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"webhookSecret": secret}),
		},
		Url: callbackURL, Method: http.MethodPost,
		Settings: map[string]string{"from": "+385916242493"},
		Headers:  []*v1.CallbackHeader{{Name: "X-Hub-Signature", Values: [][]byte{[]byte(signature)}}},
		Body:     []byte(body),
	}
}

func signed(body string) *v1.VerifyCallbackRequest {
	return callback(body, hex.EncodeToString(digest(secret, body)))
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

func unauthentic() *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
}

func malformed() *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
}

// results is a callback with these entries.
func results(entries ...object) string {
	return jsontest.Of(object{"results": append([]object{}, entries...)})
}

// The payloads follow https://www.infobip.com/docs/developer-resources/api-fundamentals/handling-errors
// and the inbound SMS of Infobip's OpenAPI specification.
func report(group, name, errorName string, errorID int) object {
	return object{
		"bulkId": "BULK-ID-123-xyz", "messageId": message, "to": "41793026727",
		"status": object{"groupName": group, "name": name}, "error": object{"id": errorID, "name": errorName},
	}
}

// delivered is the report of a message that arrived.
func delivered() object { return report("DELIVERED", "DELIVERED_TO_HANDSET", "NO_ERROR", 0) }

// arrived is the notice of delivered.
func arrived() *v1.DeliveryNotice {
	return &v1.DeliveryNotice{
		EventId: message + "/DELIVERED_TO_HANDSET", MessageId: message, Destination: "+41793026727",
		Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	}
}

const (
	replyID = "817790313235066447"
	inbound = `{"results":[{"messageId":"817790313235066447","from":"385916242492","to":"385916242493",
		"text":"QUIZ Correct answer is Paris","cleanText":"Correct answer is Paris","keyword":"QUIZ",
		"receivedAt":"2019-11-09T16:00:00.000+0000","smsCount":1}],"messageCount":1,"pendingMessageCount":0}`
)

// replied is what inbound tells when its text is this one.
func replied(text string) *v1.SMSUpdate {
	return &v1.SMSUpdate{EventId: replyID, MessageId: replyID, Destination: "+385916242492", Text: text}
}

func quiz() *v1.VerifyCallbackResponse {
	return verified(&v1.SMSEvents{Updates: []*v1.SMSUpdate{replied("QUIZ Correct answer is Paris")}})
}

func TestDeliveryReports(t *testing.T) {
	failed := func(name string, kind v1.FailureKind, code string) *v1.DeliveryNotice {
		return &v1.DeliveryNotice{
			EventId: message + "/" + name, MessageId: message, Destination: "+41793026727",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, FailureKind: kind, Code: code,
		}
	}
	body := results(
		delivered(),
		report("UNDELIVERABLE", "UNDELIVERABLE_NOT_DELIVERED", "EC_UNKNOWN_SUBSCRIBER", 1),
		report("REJECTED", "REJECTED_NETWORK", "EC_CONTENT_BLOCKED", 603),
		report("EXPIRED", "EXPIRED_EXPIRED", "EC_SOMETHING_NEW", 9999),
		report("DELIVERED", "DELIVERED_TO_OPERATOR", "NO_ERROR", 0),
		report("PENDING", "PENDING_ENROUTE", "NO_ERROR", 0),
		report("EXPIRED", "EXPIRED_DLR_UNKNOWN", "NO_ERROR", 0),
		report("REJECTED", "REJECTED_DUPLICATE_MESSAGE_ID", "NO_ERROR", 0),
		report("REJECTED", "REJECTED_FLOODING_FILTER", "EC_DESTINATION_FLOODING", 1),
		// The error and the status each tell of the flooding alone.
		report("REJECTED", "REJECTED_SOMETHING_NEW", "EC_DESTINATION_FLOODING", 1),
		report("REJECTED", "REJECTED_FLOODING_FILTER", "EC_SOMETHING_NEW", 9999),
	)
	want := verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{
		arrived(),
		failed("UNDELIVERABLE_NOT_DELIVERED", v1.FailureKind_FAILURE_KIND_DEAD_NUMBER, "1"),
		failed("REJECTED_NETWORK", v1.FailureKind_FAILURE_KIND_OPTED_OUT, "603"),
		failed("EXPIRED_EXPIRED", v1.FailureKind_FAILURE_KIND_UNSPECIFIED, "9999"),
		failed("REJECTED_FLOODING_FILTER", v1.FailureKind_FAILURE_KIND_DESTINATION, "1"),
		failed("REJECTED_SOMETHING_NEW", v1.FailureKind_FAILURE_KIND_DESTINATION, "1"),
		failed("REJECTED_FLOODING_FILTER", v1.FailureKind_FAILURE_KIND_DESTINATION, "9999"),
	}})
	silently(t, func(t *testing.T, executor integrations.Executor) {
		assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(body)), protocmp.Transform()))
	})
}

func TestReplies(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		"to the sender": {"from": "+385916242493"},
		// A STOP to another number of the account is still an opt-out.
		"to another number": {"from": "+12025550199"},
		"without a sender":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(inbound)
				request.Settings = settings
				assert.Empty(t, cmp.Diff(quiz(), verify(t, executor, request), protocmp.Transform()))
				// A retry is the same event, which the caller deduplicates.
				assert.Empty(t, cmp.Diff(quiz(), verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	sum := digest(secret, inbound)
	unsigned := signed(inbound)
	unsigned.Headers = nil
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    *v1.VerifyCallbackResponse
	}{
		"hex":                         {callback(inbound, hex.EncodeToString(sum)), quiz()},
		"hex after the algorithm":     {callback(inbound, "sha256="+hex.EncodeToString(sum)), quiz()},
		"Base64":                      {callback(inbound, base64.StdEncoding.EncodeToString(sum)), quiz()},
		"Base64 after the algorithm":  {callback(inbound, "sha256="+base64.StdEncoding.EncodeToString(sum)), quiz()},
		"a signature of another body": {callback(inbound, hex.EncodeToString(digest(secret, "other"))), unauthentic()},
		"another secret":              {callback(inbound, hex.EncodeToString(digest("other", inbound))), unauthentic()},
		"an empty signature":          {callback(inbound, ""), unauthentic()},
		"no signature":                {unsigned, unauthentic()},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(test.want, verify(t, executor, test.request), protocmp.Transform()))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	// Anyone can sign with an empty key.
	sum := digest("", inbound)
	for name, credentials := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		for encoding, signature := range map[string]string{"hex": hex.EncodeToString(sum), "Base64": base64.StdEncoding.EncodeToString(sum)} {
			for _, use := range []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_WHATSAPP_SEND} {
				t.Run(name+" "+encoding+" "+use.String(), func(t *testing.T) {
					silently(t, func(t *testing.T, executor integrations.Executor) {
						request := callback(inbound, signature)
						request.Account.Access = integrations.ByCredentials(credentials)
						request.Use = use
						assert.Empty(t, cmp.Diff(unauthentic(), verify(t, executor, request), protocmp.Transform()))
					})
				})
			}
		}
	}
}

func TestACallbackWithoutResultsIsMalformed(t *testing.T) {
	for name, body := range map[string]string{"cut off": `{"results":`, "no results": `{}`, "null for results": `{"results":null}`} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(malformed(), verify(t, executor, signed(body)), protocmp.Transform()))
			})
		})
	}
}

func TestAnUnusableEntryTakesNoOtherWithIt(t *testing.T) {
	stop := object{"messageId": replyID, "from": "385916242492", "to": "385916242493", "text": "STOP"}
	unnamed, unaddressed := delivered(), delivered()
	delete(unnamed, "messageId")
	delete(unaddressed, "to")
	for name, unusable := range map[string][]object{
		"none":                          nil,
		"an empty entry":                {{}},
		"a reply of no number":          {{"messageId": "1", "from": "Example", "text": "Hello"}},
		"a reply of a short code":       {{"messageId": "2", "from": "12345", "text": "Hello"}},
		"a reply without a text":        {{"messageId": "3", "from": "385916242492"}},
		"a reply without an id":         {{"from": "385916242492", "text": "Hello"}},
		"a report without an id":        {unnamed},
		"a report without a recipient":  {unaddressed},
		"a report of nothing but state": {{"status": object{"groupName": "DELIVERED", "name": "DELIVERED_TO_HANDSET"}}},
	} {
		t.Run(name, func(t *testing.T) {
			body := results(append(unusable, delivered(), stop)...)
			// The text is not read for an opt-out here.
			want := verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{arrived()}, Updates: []*v1.SMSUpdate{replied("STOP")}})
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(body)), protocmp.Transform()))
			})
		})
	}
}

func TestCheckConnection(t *testing.T) {
	const available, unavailable, unknown = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	balance := func(state v1.CheckState) []*v1.PermissionCheck {
		return []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ, Availability: state}}
	}
	features := []*v1.FeatureCheck{
		{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: unknown},
		{Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: unknown},
	}
	// The base URL is what the member typed, so it identifies no account.
	for name, test := range map[string]struct {
		reply reply
		want  *v1.CheckConnectionResponse
	}{
		"available": {reply{200, `{"balance":47.79134,"currency":"EUR"}`}, &v1.CheckConnectionResponse{
			Access: available, Permissions: balance(available), Features: features,
			AccountBalance: &v1.AccountBalance{Amount: 47.79134, Currency: "EUR"},
		}},
		"no balance scope": {reply{403, `{}`}, &v1.CheckConnectionResponse{Access: available, Permissions: balance(unavailable), Features: features}},
		"refused request": {reply{400, `{}`}, &v1.CheckConnectionResponse{
			Access: unknown, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		}},
		"refused key": {reply{401, `{}`}, &v1.CheckConnectionResponse{
			Access: unavailable, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.reply, func(t *testing.T, executor integrations.Executor, s *service) {
				assert.Empty(t, cmp.Diff(test.want, check(t, executor, baseURL), protocmp.Transform()))
				assert.Equal(t, []string{balanceCall}, s.calls)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	s := &service{reply: accepted()}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(infobip.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, infobip.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.bodies = nil, nil
			saved := &v1.Account{ProviderId: infobip.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
			response := send(t, executor, &v1.SendSMSRequest{Account: saved, Settings: example.Sender, To: "+12025550101", Body: "Example"})
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			assert.Equal(t, []string{smsCall}, s.calls)
			require.Len(t, s.bodies, 1)
			jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{"messages": list{object{
				"sender": "12025550102", "destinations": list{object{"to": "12025550101"}}, "content": object{"text": "Example"},
			}}}))

			request := signed(inbound)
			request.Account, request.Settings = saved, example.Sender
			assert.Empty(t, cmp.Diff(quiz(), verify(t, executor, request), protocmp.Transform()))
		})
}
