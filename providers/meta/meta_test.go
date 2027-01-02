package meta_test

import (
	"bytes"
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
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	token              = "secret-access-token"
	appSecret          = "secret-app-secret"
	verify             = "secret-verify-token"
	appID              = "670000000000001"
	numberID           = "104000000000001"
	messagingAccountID = "102000000000001"
	hookAddress        = "https://example.com/hook"
)

// The calls that more than one test names.
const (
	getUser          = "GET /v27.0/me"
	getNumber        = "GET /v27.0/" + numberID
	setNumber        = "POST /v27.0/" + numberID
	sendMarketing    = "POST /v27.0/" + numberID + "/marketing_messages"
	getTemplates     = "GET /v27.0/" + messagingAccountID + "/message_templates"
	subscribeAccount = "POST /v27.0/" + messagingAccountID + "/subscribed_apps"
	getApp           = "GET /v27.0/" + appID + "/subscriptions"
	setApp           = "POST /v27.0/" + appID + "/subscriptions"
	removeApp        = "DELETE /v27.0/" + appID + "/subscriptions"
)

var (
	credentials = map[string]string{"accessToken": token, "appId": appID, "appSecret": appSecret, "verifyToken": verify}
	settings    = map[string]string{"phoneNumberId": numberID, "messagingAccountId": messagingAccountID}
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// reply is an answer of Meta's. A lost one closes the connection in its place.
type reply struct {
	status int
	body   string
	lost   bool
}

// request is what Meta was sent.
type request struct {
	call, media, body string
	query             url.Values
}

// graph is a fake Graph API. It keeps every request, one for another host or with another token too, and answers those
// two with 418.
type graph struct {
	address *url.URL
	// token is the access token of the account, which every call but those of the app's own subscription carries.
	token    string
	answer   func(req *http.Request) reply
	mutex    sync.Mutex
	requests []request
}

// RoundTrip sends the request to the fake over a real connection and tells it the address it was meant for.
func (g *graph) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.Header.Set("X-Forwarded-Proto", req.URL.Scheme)
	clone.URL.Scheme, clone.URL.Host = g.address.Scheme, g.address.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func (g *graph) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	want := g.token
	if strings.HasSuffix(req.URL.Path, "/subscriptions") {
		want = appID + "|" + appSecret
	}
	expected := req.Header.Get("X-Forwarded-Proto") == "https" && req.Host == "graph.facebook.com" && req.Header.Get("Authorization") == "Bearer "+want
	call := req.Method + " " + req.URL.Path
	if !expected {
		call = "unexpected " + req.Method + " " + req.Host + req.URL.Path
	}
	g.mutex.Lock()
	g.requests = append(g.requests, request{call: call, media: req.Header.Get("Content-Type"), body: string(body), query: req.URL.Query()})
	g.mutex.Unlock()
	if !expected {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	answer := g.answer(req)
	if answer.lost {
		connection, _, _ := w.(http.Hijacker).Hijack()
		_ = connection.Close()
		return
	}
	if answer.status == 0 {
		answer.status = http.StatusOK
	}
	w.Header().Set("Location", "https://elsewhere.example.com/")
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

// sent are the requests so far.
func (g *graph) sent() []request {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	return append([]request{}, g.requests...)
}

// calls are the methods and paths of the requests so far.
func (g *graph) calls() []string {
	calls := []string{}
	for _, request := range g.sent() {
		calls = append(calls, request.call)
	}
	return calls
}

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// refusal is Meta's error with this code. Its text names a secret.
func refusal(status, code int) reply {
	return reply{status: status, body: jsontest.Of(object{"error": object{
		"code": code, "message": "secret text of Meta's", "error_data": object{"details": "secret recipient"},
	}})}
}

// each runs a test against the adapter embedded and over gRPC, with a Graph API of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, g *graph)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			g, registry := connect(t, answer)
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, g)
		})
	}
}

// connect registers the adapter with a fake in place of Meta.
func connect(t *testing.T, answer func(*http.Request) reply) (*graph, *executor.Registry) {
	t.Helper()
	g := &graph{token: token, answer: answer}
	fixture := httptest.NewServer(g)
	t.Cleanup(fixture.Close)
	address, err := url.Parse(fixture.URL)
	require.NoError(t, err)
	g.address = address
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(meta.New(&http.Client{Transport: g}, "")))
	return g, registry
}

// same checks a message whole.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: meta.ID, SettingsVersion: 2, Access: integrations.ByCredentials(credentials)}
}

// with is values with this field set, and without is values that lack it.
func with(values map[string]string, field, value string) map[string]string {
	changed := maps.Clone(values)
	changed[field] = value
	return changed
}

func without(values map[string]string, field string) map[string]string {
	changed := maps.Clone(values)
	delete(changed, field)
	return changed
}

// delivery is a webhook with these signatures.
func delivery(body string, signatures ...string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{Account: account(credentials), Url: hookAddress, Method: http.MethodPost, Body: []byte(body)}
	if len(signatures) != 0 {
		header := &v1.CallbackHeader{Name: "X-Hub-Signature-256"}
		for _, signature := range signatures {
			header.Values = append(header.Values, []byte(signature))
		}
		request.Headers = []*v1.CallbackHeader{header}
	}
	return request
}

// subscription is the request by which Meta verifies an address.
func subscription(query url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{Account: account(credentials), Url: hookAddress + "?" + query.Encode(), Method: http.MethodGet}
}

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func callback(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return response
}

// webhook is what the adapter reads in a signed webhook.
func webhook(t *testing.T, executor integrations.Executor, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return callback(t, executor, delivery(body, sign(appSecret, body)))
}

// verified is a whole webhook that carries these events, nothing when they are nil.
func verified(events *v1.WhatsAppEvents) *v1.VerifyCallbackResponse {
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if events != nil {
		response.Result = &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: events}
	}
	return response
}

// envelope is a webhook about an object of Meta's with one change.
func envelope(about, field string, value any) string {
	return jsontest.Of(object{"object": about, "entry": list{
		object{"id": "1", "changes": list{object{"field": field, "value": value}}},
	}})
}

// change is a webhook of WhatsApp with one change.
func change(field string, value any) string {
	return envelope("whatsapp_business_account", field, value)
}

func TestAnswersTheWebhookChallenge(t *testing.T) {
	refused := func(outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
		return &v1.VerifyCallbackResponse{Outcome: outcome}
	}
	for name, test := range map[string]struct {
		query url.Values
		want  *v1.VerifyCallbackResponse
	}{
		"right token": {
			url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verify}, "hub.challenge": {"1158201444"}},
			&v1.VerifyCallbackResponse{
				Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
				Result:  &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{Body: []byte("1158201444"), ContentType: "text/plain"}},
			},
		},
		"wrong token": {
			url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {"wrong"}, "hub.challenge": {"1"}},
			refused(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC),
		},
		"no token": {
			url.Values{"hub.mode": {"subscribe"}, "hub.challenge": {"1"}}, refused(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC),
		},
		"another mode": {
			url.Values{"hub.mode": {"unsubscribe"}, "hub.verify_token": {verify}, "hub.challenge": {"1"}},
			refused(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED),
		},
		"no challenge": {
			url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verify}}, refused(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, test.want, callback(t, executor, subscription(test.query)))
			})
		})
	}
}

// hello is a text message and its update.
func hello() (object, *v1.WhatsAppUpdate) {
	return object{"from": "12025550101", "id": "wamid.IN1", "timestamp": "1700000000", "type": "text", "text": object{"body": "hi"}},
		&v1.WhatsAppUpdate{
			EventId: "wamid.IN1", Phone: "+12025550101", OccurredAt: at(1700000000), Kind: &v1.WhatsAppUpdate_Text{Text: "hi"},
		}
}

func TestChecksWebhookSignatures(t *testing.T) {
	message, update := hello()
	body := change("messages", object{"messages": list{message}})
	signature := sign(appSecret, body)
	unauthentic := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    *v1.VerifyCallbackResponse
	}{
		"good":           {delivery(body, signature), verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{update}})},
		"bad":            {delivery(body, "sha256="+strings.Repeat("0", 64)), unauthentic},
		"another secret": {delivery(body, sign("another-secret", body)), unauthentic},
		"missing":        {delivery(body), unauthentic},
		"two":            {delivery(body, signature, signature), unauthentic},
		"no prefix":      {delivery(body, strings.TrimPrefix(signature, "sha256=")), unauthentic},
		"tampered":       {delivery(" "+body, signature), unauthentic},
		"not json":       {delivery("{", sign(appSecret, "{")), &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, test.want, callback(t, executor, test.request))
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	message, _ := hello()
	body := change("messages", object{"messages": list{message}})
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		secret  string
	}{
		// Anyone can sign with an empty key and send an empty token.
		"webhook":   {delivery(body, sign("", body)), "appSecret"},
		"challenge": {subscription(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {""}, "hub.challenge": {"1"}}), "verifyToken"},
	} {
		for state, saved := range map[string]map[string]string{"no settings": nil, "an empty secret": with(credentials, test.secret, "")} {
			t.Run(name+"/"+state, func(t *testing.T) {
				each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
					request := proto.CloneOf(test.request)
					request.Account = account(saved)
					same(t, &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, callback(t, executor, request))
				})
			})
		}
	}
}

func TestNormalizesDeliveryStatuses(t *testing.T) {
	body := change("messages", object{"statuses": list{
		object{"id": "wamid.A", "status": "sent", "timestamp": "1700000000", "recipient_id": "12025550101"},
		object{"id": "wamid.A", "status": "delivered", "timestamp": "1700000001", "recipient_id": "12025550101"},
		object{"id": "wamid.A", "status": "read", "timestamp": "1700000002", "recipient_id": "12025550101"},
		object{
			"id": "wamid.B", "status": "failed", "timestamp": "1700000003", "recipient_id": "12025550102",
			"errors": list{object{"code": 131050, "title": "private text"}},
		},
		object{"id": "wamid.C", "status": "failed", "timestamp": "1700000003", "recipient_user_id": "US.1", "errors": list{object{"code": 777}}},
		object{"id": "wamid.A", "status": "played", "timestamp": "1700000004"},
	}})
	want := verified(&v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{
		{
			EventId: "wamid.A:delivered", MessageId: "wamid.A", Destination: "+12025550101",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, Whatsapp: &v1.WhatsAppDeliveryDetails{},
		},
		{
			EventId: "wamid.A:read", MessageId: "wamid.A", Destination: "+12025550101",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_READ, Whatsapp: &v1.WhatsAppDeliveryDetails{},
		},
		{
			EventId: "wamid.B:failed", MessageId: "wamid.B", Destination: "+12025550102", Code: "131050",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, FailureKind: v1.FailureKind_FAILURE_KIND_OPTED_OUT,
			Whatsapp: &v1.WhatsAppDeliveryDetails{Diagnostic: v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED},
		},
		{
			EventId: "wamid.C:failed", MessageId: "wamid.C", Code: "777",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
			Whatsapp: &v1.WhatsAppDeliveryDetails{UserId: "US.1"},
		},
	}})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, want, webhook(t, executor, body))
	})
}

func TestNormalizesInboundMessages(t *testing.T) {
	body := change("messages", object{"messages": list{
		object{"from": "12025550101", "id": "wamid.IN1", "timestamp": "1700000000", "type": "text", "text": object{"body": "STOP"}},
		object{
			"from": "12025550101", "id": "wamid.IN2", "timestamp": "1700000001", "type": "button",
			"button": object{"payload": "unsubscribe", "text": "Stop promotions"}, "context": object{"id": "wamid.OUT"},
		},
		object{"from_user_id": exampleUser, "id": "wamid.IN3", "timestamp": "1700000002", "type": "text", "text": object{"body": "hello"}},
		object{"from": "12025550101", "id": "wamid.IN4", "timestamp": "1700000003", "type": "image", "image": object{"id": "1"}},
	}})
	want := verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{
		{EventId: "wamid.IN1", Phone: "+12025550101", OccurredAt: at(1700000000), Kind: &v1.WhatsAppUpdate_Text{Text: "STOP"}},
		{
			EventId: "wamid.IN2", Phone: "+12025550101", OccurredAt: at(1700000001),
			Kind: &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{Payload: "unsubscribe", Text: "Stop promotions", MessageId: "wamid.OUT"}},
		},
		{EventId: "wamid.IN3", UserId: exampleUser, OccurredAt: at(1700000002), Kind: &v1.WhatsAppUpdate_Text{Text: "hello"}},
	}})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, want, webhook(t, executor, body))
	})
}

func TestNormalizesMarketingPreferences(t *testing.T) {
	body := change("user_preferences", object{"user_preferences": list{
		object{"wa_id": "12025550101", "user_id": "US.1", "category": "marketing_messages", "value": "stop", "timestamp": 1700000000},
		object{"wa_id": "12025550101", "user_id": "US.1", "category": "marketing_messages", "value": "resume", "timestamp": 1700000100},
		object{"user_id": "US.2", "category": "marketing_messages", "value": "stop", "timestamp": 1700000200},
		object{"wa_id": "12025550103", "category": "something_else", "value": "stop", "timestamp": 1700000300},
	}})
	stop := &v1.WhatsAppUpdate_Marketing{Marketing: v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP}
	resume := &v1.WhatsAppUpdate_Marketing{Marketing: v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME}
	want := verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{
		{EventId: "marketing:US.1:stop:1700000000", Phone: "+12025550101", UserId: "US.1", OccurredAt: at(1700000000), Kind: stop},
		{EventId: "marketing:US.1:resume:1700000100", Phone: "+12025550101", UserId: "US.1", OccurredAt: at(1700000100), Kind: resume},
		{EventId: "marketing:US.2:stop:1700000200", UserId: "US.2", OccurredAt: at(1700000200), Kind: stop},
	}})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, want, webhook(t, executor, body))
		// A retry brings the same event ids.
		same(t, want, webhook(t, executor, body))
	})
}

// The message in another field and in another object is one that is read in its own place.
func TestIgnoresUnknownWebhookContent(t *testing.T) {
	message, _ := hello()
	for name, body := range map[string]string{
		"another field":   change("account_update", object{"event": "VERIFIED_ACCOUNT", "messages": list{message}}),
		"another status":  change("messages", object{"statuses": list{object{"id": "w", "status": "mystery"}}}),
		"another message": change("messages", object{"messages": list{object{"id": "w", "type": "reaction"}}}),
		"another member":  change("messages", object{"new": 1}),
		"another object":  envelope("page", "messages", object{"messages": list{message}}),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, verified(nil), webhook(t, executor, body))
			})
		})
	}
}

func TestOneWebhookCarriesNoticesAndUpdatesInOneCase(t *testing.T) {
	message, update := hello()
	body := change("messages", object{
		"statuses": list{object{"id": "wamid.A", "status": "delivered", "timestamp": "1700000001", "recipient_id": "12025550101"}},
		"messages": list{message},
	})
	want := verified(&v1.WhatsAppEvents{
		Notices: []*v1.DeliveryNotice{{
			EventId: "wamid.A:delivered", MessageId: "wamid.A", Destination: "+12025550101",
			Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, Whatsapp: &v1.WhatsAppDeliveryDetails{},
		}},
		Updates: []*v1.WhatsAppUpdate{update},
	})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, want, webhook(t, executor, body))
	})
}
