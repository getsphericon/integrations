package telnyx_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/telnyx"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	apiKey       = "KEY_example"
	message      = "ac012cbf-5e09-46af-a69a-7c0e2d90993c"
	profile      = "83d2343b-553f-4c5f-b8c8-fd27004f94bf"
	organization = "9d76d591-1b7d-405d-8c64-1320ee070245"
	callbackURL  = "https://example.com/hooks/fixture"

	sendCall     = "POST https://api.telnyx.com/v2/messages"
	profilesCall = "GET https://api.telnyx.com/v2/messaging_profiles?page%5Bsize%5D=1"
	balanceCall  = "GET https://api.telnyx.com/v2/balance"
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

// service answers every request in Telnyx's place and keeps what it was asked.
type service struct {
	reply reply
	// balance answers a read of the balance instead of reply.
	balance reply
	key     string
	calls   []string
	bodies  []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.telnyx.com" || req.Header.Get("Authorization") != "Bearer "+s.key {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.String())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	answer := s.reply
	if req.URL.Path == "/v2/balance" {
		answer = s.balance
	}
	return &http.Response{
		StatusCode: answer.status, Header: http.Header{"Content-Type": {"application/json"}, "Location": {"https://example.com/"}},
		Body: io.NopCloser(strings.NewReader(answer.body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, answer reply, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{reply: answer, key: apiKey}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(telnyx.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// silently is each for a test in which Telnyx must be asked nothing.
func silently(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	each(t, reply{status: http.StatusOK, body: `{}`}, func(t *testing.T, executor integrations.Executor, s *service) {
		run(t, executor)
		assert.Empty(t, s.calls)
	})
}

func account() *v1.Account {
	return &v1.Account{ProviderId: telnyx.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": apiKey})}
}

func sendRequest(settings map[string]string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{Account: account(), Settings: settings, To: "+12025550101", Body: "Example", DeliveryCallbackUrl: callbackURL}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

// accepted is Telnyx's answer to a message it took.
func accepted() reply {
	return reply{http.StatusOK, jsontest.Of(object{"data": object{
		"record_type": "message", "id": message, "to": list{object{"phone_number": "+12025550101", "status": "queued"}},
	}})}
}

func TestSendersAreSentAsTelnyxNamesThem(t *testing.T) {
	for name, test := range map[string]struct {
		settings map[string]string
		sender   object
	}{
		"number":     {map[string]string{"senderKind": "number", "from": "+12025550102"}, object{"from": "+12025550102"}},
		"short code": {map[string]string{"senderKind": "number", "from": "40404"}, object{"from": "40404"}},
		"alphanumeric": {map[string]string{"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": profile},
			object{"from": "Example", "messaging_profile_id": profile}},
		"number pool": {map[string]string{"senderKind": "profile", "from": profile}, object{"messaging_profile_id": profile}},
	} {
		t.Run(name, func(t *testing.T) {
			want := object{"to": "+12025550101", "text": "Example", "webhook_url": callbackURL, "use_profile_webhooks": false}
			maps.Copy(want, test.sender)
			each(t, accepted(), func(t *testing.T, executor integrations.Executor, s *service) {
				taken := &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: message}
				assert.Empty(t, cmp.Diff(taken, send(t, executor, sendRequest(test.settings)), protocmp.Transform()))
				assert.Equal(t, []string{sendCall}, s.calls)
				require.Len(t, s.bodies, 1)
				jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(want))
			})
		})
	}
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	const (
		refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED
		// FORBIDDEN makes the caller hold the whole sender, so what concerns one recipient does not have it.
		oneMessage  = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
		unexpected  = v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
		unreadable  = v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE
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
		"opted out": {400, `{"errors":[{"code":"40300","title":"Blocked due to STOP message"}]}`, refused,
			oneMessage, v1.FailureKind_FAILURE_KIND_OPTED_OUT, 40300},
		"invalid destination": {400, `{"errors":[{"code":"40310"}]}`, refused, oneMessage, destination, 40310},
		"number types":        {400, `{"errors":[{"code":"40301"}]}`, refused, oneMessage, destination, 40301},
		"region not allowed":  {403, `{"errors":[{"code":"40309"}]}`, refused, oneMessage, destination, 40309},
		"incompatible types":  {400, `{"errors":[{"code":"40319"}]}`, refused, oneMessage, destination, 40319},
		"spend limit": {403, `{"errors":[{"code":"40333"}]}`, refused,
			v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA, 40333},
		"refused credential": {401, `{"errors":[{"code":"10009"}]}`, refused,
			v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 10009},
		"throttled": {429, `{"errors":[{"code":"10011"}]}`, refused,
			v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 10011},
		"unknown code":          {400, `{"errors":[{"code":"49999"}]}`, refused, oneMessage, v1.FailureKind_FAILURE_KIND_VALIDATION, 49999},
		"unreadable refusal":    {404, `<html>`, refused, oneMessage, 0, 0},
		"server failure":        {503, `{}`, unconfirmed, unexpected, ambiguous, 0},
		"malformed acceptance":  {200, `{"data":`, unconfirmed, unreadable, ambiguous, 0},
		"acceptance without id": {200, `{"data":{}}`, unconfirmed, unreadable, ambiguous, 0},
		"redirect":              {307, ``, unconfirmed, unexpected, ambiguous, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{test.status, test.body}, func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: test.outcome, Diagnostic: test.diagnostic, FailureKind: test.kind, ErrorCode: test.code,
				}}
				got := send(t, executor, sendRequest(map[string]string{"senderKind": "number", "from": "+12025550102"}))
				assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
				assert.Equal(t, []string{sendCall}, s.calls)
			})
		})
	}
}

func TestIncompleteSenderIsRefusedWithoutARequest(t *testing.T) {
	silently(t, func(t *testing.T, executor integrations.Executor) {
		want := &v1.SendSMSResponse{Result: &v1.SendResult{
			Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS,
			FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
		}}
		got := send(t, executor, sendRequest(map[string]string{"senderKind": "alphanumeric", "from": "Example"}))
		assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
	})
}

// keys are a new pair of the account's keys.
func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	return public, private
}

// signed is a callback as Telnyx signs it: the timestamp, a bar and the body.
func signed(private ed25519.PrivateKey, public ed25519.PublicKey, at time.Time, body string) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	signature := ed25519.Sign(private, []byte(timestamp+"|"+body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{
			ProviderId: telnyx.ID, SettingsVersion: 1,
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

// The payloads follow https://developers.telnyx.com/docs/messaging/messages/receiving-webhooks
func report(status string, codes ...string) string {
	errors := lo.Map(codes, func(code string, _ int) object { return object{"code": code} })
	return jsontest.Of(object{
		"data": object{
			"event_type": "message.finalized", "id": "4ee8c3a6-4995-4309-a3c6-38e3db9ea4be",
			"occurred_at": "2024-01-15T21:32:14.148+00:00", "record_type": "event",
			"payload": object{
				"direction": "outbound", "id": message, "errors": errors, "messaging_profile_id": profile,
				"organization_id": organization, "from": object{"phone_number": "+13125550001"},
				"to": list{object{"phone_number": "+13125550002", "status": status}}, "type": "SMS",
			},
		},
		"meta": object{"attempt": 1, "delivered_to": "https://example.com/webhooks"},
	})
}

const inbound = `{"data":{"event_type":"message.received","id":"b301ed3f-1490-491f-995f-6e64e69674d4",
	"occurred_at":"2024-01-15T20:16:07.588+00:00","record_type":"event","payload":{"direction":"inbound",
	"id":"84cca175-9755-4859-b67f-4730d7f58aa3","messaging_profile_id":"740572b6-099c-44a1-89b9-6c92163bc68d",
	"from":{"carrier":"Example","phone_number":"+13125550001"},"text":"STOP",
	"to":[{"phone_number":"+17735550002","status":"webhook_delivered"}],"type":"SMS"}}}`

// replied is what inbound tells, with Telnyx's verdict on it.
func replied(optedOut bool) *v1.VerifyCallbackResponse {
	const id = "84cca175-9755-4859-b67f-4730d7f58aa3"
	return verified(&v1.SMSEvents{Updates: []*v1.SMSUpdate{{
		EventId: id, MessageId: id, Destination: "+13125550001", Text: "STOP", OptedOut: optedOut,
	}}})
}

func TestDeliveryReports(t *testing.T) {
	const undelivered = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	public, private := keys(t)
	for status, test := range map[string]struct {
		body    string
		verdict v1.DeliveryStatus
		kind    v1.FailureKind
		code    string
	}{
		"delivered":       {report("delivered"), v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, 0, ""},
		"delivery_failed": {report("delivery_failed", "40001"), undelivered, v1.FailureKind_FAILURE_KIND_DESTINATION, "40001"},
		"sending_failed":  {report("sending_failed", "40300"), undelivered, 0, "40300"},
		"expired":         {report("expired"), undelivered, 0, ""},
	} {
		t.Run(status, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{{
					EventId: message + "/" + status, MessageId: message, Destination: "+13125550002",
					Status: test.verdict, FailureKind: test.kind, Code: test.code,
				}}})
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(private, public, time.Now(), test.body)), protocmp.Transform()))
			})
		})
	}
}

func TestEventsThatTellNothing(t *testing.T) {
	public, private := keys(t)
	for name, body := range map[string]string{
		"sent":                 report("sent"),
		"delivery unconfirmed": report("delivery_unconfirmed"),
		"another event":        jsontest.Edit(t, report("delivered"), jsontest.Replace("/data/event_type", "message.sent")),
		"an outbound message":  jsontest.Edit(t, inbound, jsontest.Replace("/data/payload/direction", "outbound")),
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(private, public, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func TestReplies(t *testing.T) {
	const receiving = "740572b6-099c-44a1-89b9-6c92163bc68d"
	public, private := keys(t)
	for name, settings := range map[string]map[string]string{
		"to the number":       {"senderKind": "number", "from": "+17735550002"},
		"to the profile":      {"senderKind": "profile", "from": receiving},
		"to the profile's ID": {"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": receiving},
		// A STOP to another number of the account is still an opt-out.
		"to another number":       {"senderKind": "number", "from": "+12025550199"},
		"to another profile":      {"senderKind": "profile", "from": profile},
		"to another profile's ID": {"senderKind": "alphanumeric", "from": "Example", "messagingProfileId": profile},
		"without a sender":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(private, public, time.Now(), inbound)
				request.Settings = settings
				assert.Empty(t, cmp.Diff(replied(false), verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

// Only the Provider's own STOP verdict is an opt-out: a reply it did not answer itself, or answered as HELP or START,
// is not.
func TestOnlyTelnyxsVerdictIsAnOptOut(t *testing.T) {
	public, private := keys(t)
	for keyword, optedOut := range map[string]bool{"STOP": true, "HELP": false, "START": false} {
		t.Run(keyword, func(t *testing.T) {
			body := jsontest.Edit(t, inbound, jsontest.Add("/data/payload/autoresponse_type", keyword))
			silently(t, func(t *testing.T, executor integrations.Executor) {
				got := verify(t, executor, signed(private, public, time.Now(), body))
				assert.Empty(t, cmp.Diff(replied(optedOut), got, protocmp.Transform()))
			})
		})
	}
}

func TestACallbackThatIsNotAuthentic(t *testing.T) {
	public, private := keys(t)
	_, forger := keys(t)
	for name, test := range map[string]struct {
		key    ed25519.PrivateKey
		age    time.Duration
		change func(*v1.VerifyCallbackRequest)
	}{
		"forged":          {key: forger},
		"too old":         {key: private, age: 6 * time.Minute},
		"from the future": {key: private, age: -6 * time.Minute},
		"altered":         {key: private, change: func(r *v1.VerifyCallbackRequest) { r.Body = []byte(inbound) }},
		"unsigned":        {key: private, change: func(r *v1.VerifyCallbackRequest) { r.Headers = r.GetHeaders()[1:] }},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(test.key, public, time.Now().Add(-test.age), report("delivered"))
				if test.change != nil {
					test.change(request)
				}
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

// A key of the wrong length makes ed25519.Verify panic.
func TestASourceWithoutAPublicKeyTakesNoCallback(t *testing.T) {
	public, private := keys(t)
	for name, credentials := range map[string]map[string]string{
		"no settings":   nil,
		"an empty key":  {"publicKey": ""},
		"a cut-off key": {"publicKey": base64.StdEncoding.EncodeToString(public[:16])},
		"no Base64":     {"publicKey": "?"},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(private, public, time.Now(), report("delivered"))
				request.Account.Access = integrations.ByCredentials(credentials)
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	public, private := keys(t)
	for name, body := range map[string]string{
		"cut off":                      `{"data":`,
		"no type":                      jsontest.Edit(t, report("delivered"), jsontest.Remove("/data/event_type")),
		"a report without an id":       jsontest.Edit(t, report("delivered"), jsontest.Remove("/data/payload/id")),
		"a report without a recipient": jsontest.Edit(t, report("delivered"), jsontest.Remove("/data/payload/to/0")),
		"a reply of nobody":            jsontest.Edit(t, inbound, jsontest.Remove("/data/payload/from")),
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(private, public, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func TestCheckConnection(t *testing.T) {
	const available, unavailable, unknown = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	profiles := reply{200, jsontest.Of(object{"data": list{
		object{"record_type": "messaging_profile", "id": profile, "organization_id": organization},
	}})}
	// usable is the report of an account whose balance reads like this.
	usable := func(balance *v1.AccountBalance, permissions ...*v1.PermissionCheck) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{
			Access: available, AccountId: organization, AccountBalance: balance, Permissions: permissions,
			Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: unknown}},
		}
	}
	balance := func(state v1.CheckState) *v1.PermissionCheck {
		return &v1.PermissionCheck{Permission: v1.Permission_PERMISSION_ACCOUNT_BALANCE_READ, Availability: state}
	}
	failed := func(access v1.CheckState, kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access, Issue: &v1.Issue{Kind: kind}}
	}
	for name, test := range map[string]struct {
		profiles      reply
		balanceStatus int
		want          *v1.CheckConnectionResponse
	}{
		"available":             {profiles, 200, usable(&v1.AccountBalance{Amount: 300, Currency: "USD"}, balance(available))},
		"no balance permission": {profiles, 403, usable(nil, balance(unavailable))},
		"no balance":            {profiles, 500, usable(nil)},
		"no messaging profile":  {reply{200, `{"data":[]}`}, 200, failed(unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)},
		"null for the profiles": {reply{200, `{"data":null}`}, 200, failed(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"refused key":           {reply{401, `{}`}, 200, failed(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"missing permission":    {reply{403, `{}`}, 200, failed(unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"throttled":             {reply{429, `{}`}, 200, failed(unknown, v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"server failure":        {reply{500, `{}`}, 200, failed(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"malformed":             {reply{200, `<html>`}, 200, failed(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.profiles, func(t *testing.T, executor integrations.Executor, s *service) {
				s.balance = reply{test.balanceStatus, `{"data":{"record_type":"balance","balance":"300.00","currency":"USD"}}`}
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account()})
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(test.want, report, protocmp.Transform()))
				calls := []string{profilesCall}
				if test.want.GetAccess() == available {
					calls = append(calls, balanceCall)
				}
				assert.Equal(t, calls, s.calls)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	s := &service{reply: accepted(), key: "KEY0000000000000000000000000000000_example"}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(telnyx.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, telnyx.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.bodies = nil, nil
			response := send(t, executor, &v1.SendSMSRequest{
				Account:  &v1.Account{ProviderId: telnyx.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
				Settings: example.Sender, To: "+12025550101", Body: "Example",
			})
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			assert.Equal(t, []string{sendCall}, s.calls)
			require.Len(t, s.bodies, 1)
			jsontest.Same(t, []byte(s.bodies[0]), `{"from":"+12025550102","to":"+12025550101","text":"Example"}`)
		})
}
