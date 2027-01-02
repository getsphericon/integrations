package bird_test

import (
	"crypto/hmac"
	"crypto/sha256"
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
	"github.com/getsphericon/integrations/providers/bird"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	apiKey      = "bk_us1_example"
	message     = "sms_01krdgeqcxet5s7t44vh8rt9mg"
	workspace   = "ws_01krdgeqcxet5s7t44vh8rt9mg"
	profile     = "mpr_01krdg90h2m8k4v7p1x6j5n3qr"
	eventID     = "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W"
	secret      = "example-secret"
	callbackURL = "https://example.com/hooks/fixture"

	sendCall      = "POST https://us1.platform.bird.com/v1/sms/messages"
	workspaceCall = "GET https://us1.platform.bird.com/v1/workspace"
)

// object is a JSON object.
type object = map[string]any

type reply struct {
	status int
	body   string
}

// service answers every request in Bird's place and keeps what it was asked.
type service struct {
	reply reply
	// region and key are those of the account.
	region, key string
	calls       []string
	bodies      []string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != s.region+".platform.bird.com" || req.Header.Get("Authorization") != "Bearer "+s.key ||
		(req.Method == http.MethodPost && req.Header.Get("Content-Type") != "application/json") {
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
			s := &service{reply: answer, region: "us1", key: apiKey}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(bird.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// silently is each for a test in which Bird must be asked nothing.
func silently(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	each(t, reply{status: http.StatusOK, body: `{}`}, func(t *testing.T, executor integrations.Executor, s *service) {
		run(t, executor)
		assert.Empty(t, s.calls)
	})
}

func account(region, key string) *v1.Account {
	return &v1.Account{
		ProviderId: bird.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"region": region, "apiKey": key}),
	}
}

func sendRequest(settings map[string]string) *v1.SendSMSRequest {
	return &v1.SendSMSRequest{
		Account: account("us1", apiKey), Settings: settings, To: "+12025550101", Body: "Example", DeliveryCallbackUrl: callbackURL,
	}
}

func numberSender() map[string]string {
	return map[string]string{"senderKind": "number", "from": "+12025550102"}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendSMSRequest) *v1.SendSMSResponse {
	t.Helper()
	response, err := executor.SendSMS(t.Context(), request)
	require.NoError(t, err)
	return response
}

// accepted is Bird's answer to a message it took.
func accepted() reply {
	return reply{http.StatusAccepted, jsontest.Of(object{"id": message, "direction": "outbound", "status": "accepted", "to": "+12025550101"})}
}

func TestSendersAreSentAsBirdNamesThem(t *testing.T) {
	for name, test := range map[string]struct {
		region, key string
		settings    map[string]string
		want        object
	}{
		"number": {"us1", apiKey, numberSender(), object{"from": "+12025550102", "category": "marketing"}},
		"short code in Europe": {"eu1", "bk_eu1_example", map[string]string{"senderKind": "number", "from": "24680", "category": "transactional"},
			object{"from": "24680", "category": "transactional"}},
		"alphanumeric": {"us1", apiKey, map[string]string{"senderKind": "alphanumeric", "from": "My-Brand", "category": "service"},
			object{"from": "My-Brand", "category": "service"}},
		"profile": {"us1", apiKey, map[string]string{"senderKind": "profile", "from": profile, "category": "authentication"},
			object{"messaging_profile_id": profile, "category": "authentication", "options": object{"callback_url": nil}}},
	} {
		t.Run(name, func(t *testing.T) {
			want := object{"to": "+12025550101", "text": "Example"}
			maps.Copy(want, test.want)
			each(t, accepted(), func(t *testing.T, executor integrations.Executor, s *service) {
				s.region, s.key = test.region, test.key
				request := sendRequest(test.settings)
				request.Account = account(test.region, test.key)
				taken := &v1.SendSMSResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: message}
				assert.Empty(t, cmp.Diff(taken, send(t, executor, request), protocmp.Transform()))
				assert.Equal(t, []string{"POST https://" + test.region + ".platform.bird.com/v1/sms/messages"}, s.calls)
				require.Len(t, s.bodies, 1)
				jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(want))
			})
		})
	}
}

func refusal(code string) string {
	return jsontest.Of(object{"error": object{"type": "validation_error", "code": code, "message": "Example", "request_id": "req_example"}})
}

func TestSendRefusalsAndUnknownAcceptance(t *testing.T) {
	const (
		refused, unconfirmed = v1.SendOutcome_SEND_OUTCOME_REFUSED, v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED

		optedOut    = v1.FailureKind_FAILURE_KIND_OPTED_OUT
		destination = v1.FailureKind_FAILURE_KIND_DESTINATION
		permission  = v1.FailureKind_FAILURE_KIND_PERMISSION
		ambiguous   = v1.FailureKind_FAILURE_KIND_AMBIGUOUS

		rejected   = v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
		forbidden  = v1.Diagnostic_DIAGNOSTIC_FORBIDDEN
		unexpected = v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS
	)
	for name, test := range map[string]struct {
		status     int
		body       string
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
		code       int32
	}{
		"suppressed":                            {422, refusal("E12077"), refused, rejected, optedOut, 12077},
		"preference":                            {422, refusal("E25000"), refused, rejected, optedOut, 25000},
		"invalid recipient":                     {422, refusal("E12087"), refused, rejected, destination, 12087},
		"country not enabled":                   {422, refusal("E12020"), refused, rejected, destination, 12020},
		"sender not registered for the country": {422, refusal("E12014"), refused, rejected, destination, 12014},
		"unknown messaging profile":             {422, refusal("E12127"), refused, forbidden, permission, 12127},
		"too long":                              {422, refusal("E12001"), refused, rejected, v1.FailureKind_FAILURE_KIND_CONTENT, 12001},
		"sender not held":                       {422, refusal("E12056"), refused, forbidden, permission, 12056},
		"missing scope":                         {403, refusal("E02035"), refused, forbidden, permission, 2035},
		"refused key": {401, refusal("E02072"), refused,
			v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, 2072},
		"empty wallet": {402, refusal("E07001"), refused,
			v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA, 7001},
		"no rate": {402, refusal("E07003"), refused, rejected, 0, 7003},
		"throttled": {429, refusal("E01003"), refused,
			v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 1003},
		"wrong region":              {421, refusal("E01010"), refused, rejected, v1.FailureKind_FAILURE_KIND_VALIDATION, 1010},
		"reused idempotency key":    {409, refusal("E01005"), refused, rejected, 0, 1005},
		"unreadable refusal":        {404, `<html>`, refused, rejected, 0, 0},
		"in progress":               {409, refusal("E01004"), unconfirmed, unexpected, ambiguous, 0},
		"conflict without a reason": {409, `{}`, unconfirmed, unexpected, ambiguous, 0},
		"server failure":            {503, refusal("E12000"), unconfirmed, unexpected, ambiguous, 0},
		"no message id":             {202, `{}`, unconfirmed, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, ambiguous, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{test.status, test.body}, func(t *testing.T, executor integrations.Executor, s *service) {
				want := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: test.outcome, Diagnostic: test.diagnostic, FailureKind: test.kind, ErrorCode: test.code,
				}}
				assert.Empty(t, cmp.Diff(want, send(t, executor, sendRequest(numberSender())), protocmp.Transform()))
				assert.Equal(t, []string{sendCall}, s.calls)
			})
		})
	}
}

func TestBadSettingsAreRefusedWithoutARequest(t *testing.T) {
	sender := func(kind, from string) func(*v1.SendSMSRequest) {
		return func(r *v1.SendSMSRequest) { r.Settings = map[string]string{"senderKind": kind, "from": from} }
	}
	for name, change := range map[string]func(*v1.SendSMSRequest){
		"key of the other region": func(r *v1.SendSMSRequest) { r.Account = account("eu1", apiKey) },
		"unknown region":          func(r *v1.SendSMSRequest) { r.Account = account("example.com/", apiKey) },
		"key with a newline":      func(r *v1.SendSMSRequest) { r.Account = account("us1", "bk_us1_a\nb") },
		"unknown category":        func(r *v1.SendSMSRequest) { r.Settings["category"] = "other" },
		"short alphanumeric":      sender("alphanumeric", "ab"),
		"digits as alphanumeric":  sender("alphanumeric", "12345"),
		"bad profile":             sender("profile", "mpr_x"),
		"national recipient":      func(r *v1.SendSMSRequest) { r.To = "2025550101" },
		"empty body":              func(r *v1.SendSMSRequest) { r.Body = "" },
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := sendRequest(numberSender())
				change(request)
				want := &v1.SendSMSResponse{Result: &v1.SendResult{
					Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS,
					FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
				}}
				assert.Empty(t, cmp.Diff(want, send(t, executor, request), protocmp.Transform()))
			})
		})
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
		Account: &v1.Account{
			ProviderId: bird.ID, SettingsVersion: 1,
			Access: integrations.ByCredentials(map[string]string{"webhookSecret": "whsec_" + base64.StdEncoding.EncodeToString([]byte(secret))}),
		},
		Url: callbackURL, Method: http.MethodPost,
		Headers: []*v1.CallbackHeader{
			{Name: "Webhook-Id", Values: [][]byte{[]byte(eventID)}},
			{Name: "Webhook-Timestamp", Values: [][]byte{[]byte(timestamp)}},
			{Name: "Webhook-Signature", Values: [][]byte{[]byte(signature(key, timestamp, body))}},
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

// The payloads follow https://bird.com/docs/guides/sms/events
func report(kind, failure string) string {
	data := object{
		"sms_id": message, "workspace_id": workspace, "content_type": "sms", "from": "+12025550188", "to": "+15551234567",
		"country_code": "US", "segments": object{"count": 1, "encoding": "GSM_7BIT", "characters": 41},
	}
	if failure != "" {
		data["error"] = object{
			"code": failure, "description": "carrier_rejected", "carrier_error_code": "104",
			"occurred_at": "2026-06-10T14:30:12Z", "permanent": true,
		}
	}
	return jsontest.Of(object{"type": kind, "timestamp": "2026-06-10T14:30:12Z", "data": data})
}

func inbound() string {
	return jsontest.Of(object{"type": "sms.received", "timestamp": "2026-06-10T14:32:18Z", "data": object{
		"sms_id": message, "workspace_id": workspace, "content_type": "sms", "from": "+15551234567", "to": "+12025550188",
		"country_code": "US", "text": "STOP", "segments": object{"count": 1, "encoding": "GSM_7BIT", "characters": 4},
	}})
}

// replied is what inbound tells. The text is not read for an opt-out here.
func replied() *v1.VerifyCallbackResponse {
	return updated(&v1.SMSUpdate{EventId: eventID, MessageId: message, Destination: "+15551234567", Country: "US", Text: "STOP"})
}

func suppression(reason string) string {
	return jsontest.Of(object{"type": "sms_suppression.created", "timestamp": "2026-08-25T14:52:03.192524705Z", "data": object{
		"suppression_id": "ssu_01krdgeqcxet5s7t44vh8rt9mg", "destination": "+15550001234", "originator": "+15557654321",
		"reason": reason, "workspace_id": workspace,
	}})
}

func TestDeliveryReports(t *testing.T) {
	const delivered, undelivered = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	for _, test := range []struct {
		kind, failure string
		status        v1.DeliveryStatus
		failureKind   v1.FailureKind
	}{
		{"sms.delivered", "", delivered, 0},
		{"sms.undelivered", "unreachable", undelivered, 0},
		{"sms.failed", "invalid_destination", undelivered, v1.FailureKind_FAILURE_KIND_DEAD_NUMBER},
		{"sms.failed", "recipient_opted_out", undelivered, v1.FailureKind_FAILURE_KIND_OPTED_OUT},
		{"sms.failed", "sender_unregistered", undelivered, v1.FailureKind_FAILURE_KIND_PERMISSION},
		{"sms.rejected", "insufficient_balance", undelivered, v1.FailureKind_FAILURE_KIND_QUOTA},
		{"sms.expired", "unknown", undelivered, 0},
	} {
		t.Run(test.kind+" "+test.failure, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := verified(&v1.SMSEvents{Notices: []*v1.DeliveryNotice{{
					EventId: eventID, MessageId: message, Destination: "+15551234567",
					Status: test.status, FailureKind: test.failureKind, Code: test.failure,
				}}})
				got := verify(t, executor, signed(secret, time.Now(), report(test.kind, test.failure)))
				assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
			})
		})
	}
}

func TestRepliesAndOptOuts(t *testing.T) {
	optedOut := updated(&v1.SMSUpdate{EventId: eventID, Destination: "+15550001234", OptedOut: true})
	for name, test := range map[string]struct {
		body string
		want *v1.VerifyCallbackResponse
	}{
		"a reply":                    {inbound(), replied()},
		"a keyword":                  {suppression("keyword_stop"), optedOut},
		"an opt-out at the operator": {suppression("carrier_opted_out"), optedOut},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				assert.Empty(t, cmp.Diff(test.want, verify(t, executor, signed(secret, time.Now(), test.body)), protocmp.Transform()))
			})
		})
	}
}

func TestEventsThatTellNothing(t *testing.T) {
	for name, body := range map[string]string{
		"accepted":                 report("sms.accepted", ""),
		"sent":                     report("sms.sent", ""),
		"a test of the dashboard":  `{"type":"sms.delivered","test":true}`,
		"the customer's own entry": suppression("manual"),
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(secret, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func TestACallbackIsSignedWithBothSecretsDuringARotation(t *testing.T) {
	silently(t, func(t *testing.T, executor integrations.Executor) {
		request := signed("new-secret", time.Now(), inbound())
		timestamp := string(request.GetHeaders()[1].GetValues()[0])
		header := request.GetHeaders()[2]
		header.Values = [][]byte{[]byte(string(header.GetValues()[0]) + " " + signature(secret, timestamp, inbound()))}
		assert.Empty(t, cmp.Diff(replied(), verify(t, executor, request), protocmp.Transform()))
	})
}

func TestACallbackThatIsNotAuthentic(t *testing.T) {
	for name, test := range map[string]struct {
		key    string
		age    time.Duration
		change func(*v1.VerifyCallbackRequest)
	}{
		"forged":          {key: "forged"},
		"too old":         {key: secret, age: 6 * time.Minute},
		"from the future": {key: secret, age: -6 * time.Minute},
		"altered": {key: secret, change: func(r *v1.VerifyCallbackRequest) {
			r.Body = []byte(suppression("keyword_stop"))
		}},
		"unsigned": {key: secret, change: func(r *v1.VerifyCallbackRequest) { r.Headers = r.GetHeaders()[:2] }},
		// The secret breaks off after the bytes that the callback is signed with.
		"a secret that is no Base64": {key: "exa", change: func(r *v1.VerifyCallbackRequest) {
			r.Account.Access = integrations.ByCredentials(map[string]string{"webhookSecret": "whsec_ZXhh?"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				request := signed(test.key, time.Now().Add(-test.age), inbound())
				if test.change != nil {
					test.change(request)
				}
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, credentials := range map[string]map[string]string{
		"no settings":            nil,
		"an empty secret":        {"webhookSecret": ""},
		"a secret of its prefix": {"webhookSecret": "whsec_"},
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				// Anyone can sign with an empty key.
				request := signed("", time.Now(), inbound())
				request.Account.Access = integrations.ByCredentials(credentials)
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, request), protocmp.Transform()))
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"cut off":                         `{"type":`,
		"no type":                         jsontest.Edit(t, report("sms.delivered", ""), jsontest.Remove("/type")),
		"a report without data":           `{"type":"sms.delivered"}`,
		"a report without an id":          jsontest.Edit(t, report("sms.delivered", ""), jsontest.Remove("/data/sms_id")),
		"a report without a recipient":    jsontest.Edit(t, report("sms.delivered", ""), jsontest.Remove("/data/to")),
		"a reply without data":            `{"type":"sms.received","data":{}}`,
		"a reply without an id":           jsontest.Edit(t, inbound(), jsontest.Remove("/data/sms_id")),
		"a reply of nobody":               jsontest.Edit(t, inbound(), jsontest.Remove("/data/from")),
		"an opt-out of nobody":            jsontest.Edit(t, suppression("keyword_stop"), jsontest.Remove("/data/destination")),
		"an opt-out with nothing but why": `{"type":"sms_suppression.created","data":{"reason":"keyword_stop"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			silently(t, func(t *testing.T, executor integrations.Executor) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
				assert.Empty(t, cmp.Diff(want, verify(t, executor, signed(secret, time.Now(), body)), protocmp.Transform()))
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, region string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(region, apiKey)})
	require.NoError(t, err)
	return report
}

// unavailable is the report of an account that cannot be used for this reason.
func unavailable(kind v1.IssueKind) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: kind}}
}

func TestCheckConnection(t *testing.T) {
	available := func(sending v1.CheckState) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: workspace,
			Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_SMS_SEND, Availability: sending}},
		}
	}
	found := jsontest.Of(object{"id": workspace, "organization_id": "org_01krdgeqcxet5s7t44vh8rt9mg", "name": "Example", "suspended_at": nil})
	suspended := jsontest.Of(object{"id": workspace, "suspended_at": "2026-06-10T14:30:00Z"})
	for name, test := range map[string]struct {
		reply reply
		want  *v1.CheckConnectionResponse
	}{
		"available":     {reply{200, found}, available(v1.CheckState_CHECK_STATE_UNKNOWN)},
		"suspended":     {reply{200, suspended}, available(v1.CheckState_CHECK_STATE_UNAVAILABLE)},
		"refused key":   {reply{401, `{}`}, unavailable(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"wrong region":  {reply{421, `{}`}, unavailable(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"missing scope": {reply{403, `{}`}, unavailable(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.reply, func(t *testing.T, executor integrations.Executor, s *service) {
				assert.Empty(t, cmp.Diff(test.want, check(t, executor, "us1"), protocmp.Transform()))
				assert.Equal(t, []string{workspaceCall}, s.calls)
			})
		})
	}
	t.Run("key of the other region", func(t *testing.T) {
		silently(t, func(t *testing.T, executor integrations.Executor) {
			want := unavailable(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)
			assert.Empty(t, cmp.Diff(want, check(t, executor, "eu1"), protocmp.Transform()))
		})
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	s := &service{reply: accepted(), region: "us1", key: apiKey}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(bird.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, bird.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls, s.bodies = nil, nil
			saved := &v1.Account{ProviderId: bird.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}
			response := send(t, executor, &v1.SendSMSRequest{Account: saved, Settings: example.Sender, To: "+12025550101", Body: "Example"})
			assert.Equal(t, v1.SendOutcome_SEND_OUTCOME_ACCEPTED, response.GetResult().GetOutcome())
			assert.Equal(t, []string{sendCall}, s.calls)
			require.Len(t, s.bodies, 1)
			jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{
				"from": "+12025550102", "category": "marketing", "to": "+12025550101", "text": "Example",
			}))

			request := signed(secret, time.Now(), inbound())
			request.Account = saved
			assert.Empty(t, cmp.Diff(replied(), verify(t, executor, request), protocmp.Transform()))
		})
}
