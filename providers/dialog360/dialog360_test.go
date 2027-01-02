package dialog360_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/dialog360"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	key      = "secret-api-key"
	secret   = "secret-platform-secret"
	numberID = "106540352242922"
	number   = "+12025550100"
)

const (
	sendMarketing = "POST /marketing_messages"
	getHealth     = "GET /health_status"
)

var credentials = map[string]string{"phoneNumber": number, "apiKey": key, "webhookSecret": secret}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// reply is an answer of 360dialog's. A lost one closes the connection in its place.
type reply struct {
	status int
	body   string
	lost   bool
}

// request is what 360dialog was sent.
type request struct {
	call, media, body string
	query             url.Values
}

// service is a fake 360dialog. It keeps every request, one for another host or with another key too, and answers those
// two with 418.
type service struct {
	address  *url.URL
	key      string
	reply    reply
	mutex    sync.Mutex
	requests []request
}

// RoundTrip sends the request to the fake over a real connection and tells it the address it was meant for.
func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.Header.Set("X-Forwarded-Proto", req.URL.Scheme)
	clone.URL.Scheme, clone.URL.Host = s.address.Scheme, s.address.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func (s *service) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	expected := req.Header.Get("X-Forwarded-Proto") == "https" && req.Host == "waba-v2.360dialog.io" &&
		req.Header.Get("D360-API-KEY") == s.key && req.Header.Get("Authorization") == ""
	call := req.Method + " " + req.URL.Path
	if !expected {
		call = "unexpected " + req.Method + " " + req.Host + req.URL.Path
	}
	s.mutex.Lock()
	s.requests = append(s.requests, request{call: call, media: req.Header.Get("Content-Type"), body: string(body), query: req.URL.Query()})
	s.mutex.Unlock()
	if !expected {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	if s.reply.lost {
		connection, _, _ := w.(http.Hijacker).Hijack()
		_ = connection.Close()
		return
	}
	w.Header().Set("Location", "https://elsewhere.example.com/")
	w.WriteHeader(max(s.reply.status, http.StatusOK))
	_, _ = io.WriteString(w, s.reply.body)
}

// sent are the requests so far.
func (s *service) sent() []request {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]request{}, s.requests...)
}

// calls are the methods and paths of the requests so far.
func (s *service) calls() []string {
	calls := []string{}
	for _, request := range s.sent() {
		calls = append(calls, request.call)
	}
	return calls
}

// connect registers the adapter with a fake that gives every request this answer.
func connect(t *testing.T, answer reply) (*service, *executor.Registry) {
	t.Helper()
	s := &service{key: key, reply: answer}
	fixture := httptest.NewServer(s)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	require.NoError(t, err)
	s.address = address
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(dialog360.New(&http.Client{Transport: s})))
	return s, registry
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, answer reply, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s, registry := connect(t, answer)
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// same checks a message whole.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: dialog360.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}
}

// with is the credentials with this field set, and without is the credentials that lack it.
func with(field, value string) map[string]string {
	changed := maps.Clone(credentials)
	changed[field] = value
	return changed
}

func without(field string) map[string]string {
	changed := maps.Clone(credentials)
	delete(changed, field)
	return changed
}

func sendRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		Account: account(credentials), To: "+12025550101",
		Template: &v1.WhatsAppTemplate{
			Name: "order_update", Language: "en",
			BodyParameters: []*v1.WhatsAppParameter{{Text: "Ann"}},
			Header:         &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "A-1"}},
			UrlButtons:     []*v1.WhatsAppURLButton{{Index: 0, Suffix: "abc"}},
		},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendWhatsAppRequest) *v1.SendWhatsAppResponse {
	t.Helper()
	response, err := executor.SendWhatsApp(t.Context(), request)
	require.NoError(t, err)
	return response
}

// taken is the answer to an accepted message with this status, and accepted what the adapter makes of it.
func taken(status string) reply {
	return reply{body: jsontest.Of(object{
		"messaging_product": "whatsapp", "contacts": list{object{"input": "12025550101", "wa_id": "12025550101"}},
		"messages": list{object{"id": "wamid.X", "message_status": status}},
	})}
}

var accepted = &v1.SendWhatsAppResponse{
	Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: "wamid.X",
}

// notSent is a definite refusal with Meta's code, 0 for none.
func notSent(diagnostic v1.Diagnostic, kind v1.FailureKind, code int32) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Result: &v1.SendResult{
		Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: code,
	}}
}

// wantMessage checks that one message was sent, with these components.
func wantMessage(t *testing.T, s *service, components list) {
	t.Helper()
	require.Equal(t, []string{sendMarketing}, s.calls())
	sent := s.sent()[0]
	assert.Empty(t, sent.query)
	assert.Equal(t, "application/json", sent.media)
	jsontest.Same(t, []byte(sent.body), jsontest.Of(object{
		"messaging_product": "whatsapp", "recipient_type": "individual", "to": "12025550101", "type": "template",
		"template": object{"name": "order_update", "language": object{"code": "en"}, "components": components},
	}))
}

func TestSendsTemplatesToTheMarketingEndpoint(t *testing.T) {
	for _, status := range []string{"accepted", "held_for_quality_assessment", "paused"} {
		t.Run(status, func(t *testing.T) {
			each(t, taken(status), func(t *testing.T, executor integrations.Executor, s *service) {
				same(t, accepted, send(t, executor, sendRequest()))
				wantMessage(t, s, list{
					object{"type": "header", "parameters": list{object{"type": "text", "text": "A-1"}}},
					object{"type": "body", "parameters": list{object{"type": "text", "text": "Ann"}}},
					object{"type": "button", "sub_type": "url", "index": 0, "parameters": list{object{"type": "text", "text": "abc"}}},
				})
			})
		})
	}
}

func TestSendsNamedParameters(t *testing.T) {
	each(t, taken("accepted"), func(t *testing.T, executor integrations.Executor, s *service) {
		message := sendRequest()
		message.Template.Header = &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}}
		message.Template.BodyParameters = []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}}
		message.Template.UrlButtons = []*v1.WhatsAppURLButton{{Suffix: "abc", ParameterName: "code"}}
		same(t, accepted, send(t, executor, message))
		wantMessage(t, s, list{
			object{"type": "header", "parameters": list{object{"type": "text", "parameter_name": "shop", "text": "Acme"}}},
			object{"type": "body", "parameters": list{object{"type": "text", "parameter_name": "first_name", "text": "Ann"}}},
			object{"type": "button", "sub_type": "url", "index": 0, "parameters": list{
				object{"type": "text", "parameter_name": "code", "text": "abc"},
			}},
		})
	})
}

func TestSendClassifiesRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		status     int
		body       string
		code       int32
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
	}{
		"wrong key":            {401, `{"error":"Invalid api token."}`, 0, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		"balance":              {403, `{"error":"Sending is blocked","code":"insufficient_balance"}`, 0, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"blocked":              {403, `{"error":"The endpoint is blocked"}`, 0, v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"wrapped code":         {400, `{"detail":{"error":{"message":"(#131055) Method not allowed","type":"OAuthException","code":131055}}}`, 131055, v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"bare code":            {400, `{"error":{"code":132001}}`, 132001, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"unpaid number":        {400, `{"error":{"code":131042}}`, 131042, v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		"not marketing":        {400, `{"error":{"code":134100}}`, 134100, v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT},
		"unknown code":         {400, `{"error":{"code":135000}}`, 135000, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"rate limit prose":     {400, `{"error":"You have exceeded the endpoint rate limit."}`, 0, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"rate limit status":    {429, `slow down`, 0, v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		"payment prose":        {400, `{"meta":{"success":false,"http_code":400,"developer_message":"Could not send message due to lack of payment."}}`, 0, v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA},
		"other prose":          {400, `{"error":"Your WhatsApp for Business API has been disabled"}`, 0, v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
		"unauthorized no JSON": {401, `nope`, 0, v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{status: test.status, body: test.body}, func(t *testing.T, executor integrations.Executor, s *service) {
				same(t, notSent(test.diagnostic, test.kind, test.code), send(t, executor, sendRequest()))
				assert.Equal(t, []string{sendMarketing}, s.calls())
			})
		})
	}
}

func TestSendLeavesAcceptanceUnknown(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.Diagnostic
	}{
		"dropped":       {reply{lost: true}, v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT},
		"server error":  {reply{status: 502, body: `{"error":"WhatsApp for Business API not available"}`}, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"redirect":      {reply{status: 307}, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"no message":    {reply{body: `{"messages":[]}`}, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"no message id": {reply{body: `{"messages":[{}]}`}, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.reply, func(t *testing.T, executor integrations.Executor, s *service) {
				same(t, &v1.SendWhatsAppResponse{Result: &v1.SendResult{
					Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: test.want, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
				}}, send(t, executor, sendRequest()))
				assert.Equal(t, []string{sendMarketing}, s.calls())
			})
		})
	}
}

func TestSendRefusesBadSettingsWithoutACall(t *testing.T) {
	for name, unusable := range map[string]map[string]string{
		"no number":           without("phoneNumber"),
		"no key":              without("apiKey"),
		"a key of two words":  with("apiKey", "two words"),
		"a number with marks": with("phoneNumber", "+1 202-555-0100"),
		"a number, no plus":   with("phoneNumber", "12025550100"),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, taken("accepted"), func(t *testing.T, executor integrations.Executor, s *service) {
				message := sendRequest()
				message.Account = account(unusable)
				same(t, notSent(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), send(t, executor, message))
				assert.Empty(t, s.calls())
			})
		})
	}
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

// delivery is a webhook with these signatures.
func delivery(body string, signatures ...string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{
		Account: account(credentials), Url: "https://example.com/hook", Method: http.MethodPost, Body: []byte(body),
	}
	if len(signatures) != 0 {
		header := &v1.CallbackHeader{Name: "X-360dialog-Signature"}
		for _, signature := range signatures {
			header.Values = append(header.Values, []byte(signature))
		}
		request.Headers = []*v1.CallbackHeader{header}
	}
	return request
}

func verify(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

func change(field string, value object) string {
	return jsontest.Of(object{"object": "whatsapp_business_account", "entry": list{
		object{"id": "WABA_ID", "changes": list{object{"field": field, "value": value}}},
	}})
}

// delivered is a webhook with one delivery, and the response that gives it.
func delivered() (string, *v1.VerifyCallbackResponse) {
	body := change("messages", object{"statuses": list{object{"id": "w2", "status": "delivered", "timestamp": "1700000000"}}})
	return body, &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: &v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{{
			EventId: "w2:delivered", MessageId: "w2", Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, Whatsapp: &v1.WhatsAppDeliveryDetails{},
		}}}},
	}
}

func TestChecksWebhookSignatures(t *testing.T) {
	body, good := delivered()
	signature := sign(secret, body)
	unauthentic := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	challenge := delivery(body, signature)
	challenge.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    *v1.VerifyCallbackResponse
	}{
		"good":           {delivery(body, signature), good},
		"bad":            {delivery(body, strings.Repeat("0", 64)), unauthentic},
		"another secret": {delivery(body, sign("another-secret", body)), unauthentic},
		"missing":        {delivery(body), unauthentic},
		"two":            {delivery(body, signature, signature), unauthentic},
		"prefixed":       {delivery(body, "sha256="+signature), unauthentic},
		"tampered":       {delivery(" "+body, signature), unauthentic},
		"not json":       {delivery("{", sign(secret, "{")), malformed},
		"challenge":      {challenge, malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *service) {
				same(t, test.want, verify(t, executor, test.request))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body, _ := delivered()
	for name, saved := range map[string]map[string]string{"no settings": nil, "an empty secret": with("webhookSecret", "")} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *service) {
				// Anyone can sign with an empty key.
				request := delivery(body, sign("", body))
				request.Account = account(saved)
				same(t, &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, verify(t, executor, request))
			})
		})
	}
}

// What can be read of a webhook is taken and the loss is told, as with Meta.
func TestTakesWhatItCanReadOfAWebhook(t *testing.T) {
	_, want := delivered()
	want.Incomplete = true
	body := change("messages", object{"statuses": list{
		object{"id": "w1", "status": "delivered", "timestamp": "soon"},
		object{"id": "w2", "status": "delivered", "timestamp": "1700000000"},
	}})
	each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *service) {
		same(t, want, verify(t, executor, delivery(body, sign(secret, body))))
	})
}

// The payloads are those of 360dialog's webhook reference.
func TestNormalizesWebhooks(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.WhatsAppEvents
	}{
		"a failed message": {
			change("messages", object{"statuses": list{object{
				"id": "wamid.A", "status": "failed", "timestamp": "1689380458", "recipient_id": "15551234567",
				"errors": list{object{"code": 131014, "title": "text"}},
			}}}),
			&v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{{
				EventId: "wamid.A:failed", MessageId: "wamid.A", Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED,
				Destination: "+15551234567", Code: "131014", FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS, Whatsapp: &v1.WhatsAppDeliveryDetails{},
			}}},
		},
		"a button": {
			change("messages", object{
				"messaging_product": "whatsapp", "metadata": object{"display_phone_number": "15550000000", "phone_number_id": numberID},
				"contacts": list{object{"profile": object{"name": "Ann"}, "wa_id": "12025550101"}},
				"messages": list{object{
					"context": object{"from": "15550000000", "id": "wamid.OUT"}, "from": "12025550101", "id": "wamid.IN",
					"timestamp": "1700000000", "type": "button", "button": object{"text": "No", "payload": "No-Button-Payload"},
				}},
			}),
			&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{{
				EventId: "wamid.IN", Phone: "+12025550101", BusinessPhoneNumberId: numberID, OccurredAt: &timestamppb.Timestamp{Seconds: 1700000000},
				Kind: &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{Payload: "No-Button-Payload", Text: "No", MessageId: "wamid.OUT"}},
			}}},
		},
		"a stop": {
			change("user_preferences", object{"user_preferences": list{object{
				"wa_id": "16505551234", "category": "marketing_messages", "value": "stop", "timestamp": 1731705721,
			}}}),
			&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{{
				EventId: "marketing:16505551234:stop:1731705721", Phone: "+16505551234", OccurredAt: &timestamppb.Timestamp{Seconds: 1731705721},
				Kind: &v1.WhatsAppUpdate_Marketing{Marketing: v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP},
			}}},
		},
		"an envelope of 360dialog's own": {`{"id":"1","event":"history","data":{}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, reply{}, func(t *testing.T, executor integrations.Executor, _ *service) {
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
				if test.want != nil {
					want.Result = &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: test.want}
				}
				same(t, want, verify(t, executor, delivery(test.body, sign(secret, test.body))))
			})
		})
	}
}

func TestChecksTheConnection(t *testing.T) {
	const shown = "+1 202-555-0100"
	const (
		available   = v1.CheckState_CHECK_STATE_AVAILABLE
		unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
		unknown     = v1.CheckState_CHECK_STATE_UNKNOWN
	)
	health := func(can, display string) reply {
		return reply{body: jsontest.Of(object{
			"health_status": object{"can_send_message": can, "entities": list{
				object{"entity_type": "PHONE_NUMBER", "id": numberID, "can_send_message": can},
			}},
			"display_phone_number": display, "id": numberID,
		})}
	}
	// works is the report of a key that is right, and fails the one of a key that is not known to be.
	works := func(send v1.CheckState, issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: available, AccountId: numberID, Features: []*v1.FeatureCheck{{
			Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: send, Issue: issue,
		}}}
	}
	fails := func(access v1.CheckState, kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access, Issue: &v1.Issue{Kind: kind}}
	}
	for name, test := range map[string]struct {
		reply reply
		want  *v1.CheckConnectionResponse
	}{
		"available":      {health("AVAILABLE", shown), works(available, nil)},
		"limited":        {health("LIMITED", shown), works(available, nil)},
		"blocked":        {health("BLOCKED", shown), works(unavailable, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})},
		"another state":  {health("SOMETHING_NEW", shown), works(unknown, nil)},
		"no display":     {health("AVAILABLE", ""), works(available, nil)},
		"another number": {health("AVAILABLE", "+1 202-555-0199"), fails(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"bad key":        {reply{status: 401, body: `{"error":"Invalid api token."}`}, fails(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"forbidden":      {reply{status: 403, body: `{"error":"The endpoint is blocked"}`}, fails(unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"empty balance": {
			reply{status: 403, body: `{"error":"Sending is blocked","code":"insufficient_balance"}`}, fails(unknown, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED),
		},
		"no id": {reply{body: `{}`}, fails(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.reply, func(t *testing.T, executor integrations.Executor, s *service) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(credentials)})
				require.NoError(t, err)
				same(t, test.want, report)
				assert.Equal(t, []request{{call: getHealth, query: url.Values{"fields": {"display_phone_number"}}}}, s.sent())
			})
		})
	}
}
