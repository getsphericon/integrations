package helpscout_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	_ "embed"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/helpscout"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	//go:embed testdata/customers.json
	sampleCustomers string
	// sampleConversation is a closed conversation as the API has it.
	//go:embed testdata/conversation.json
	sampleConversation string
	// sampleWebhook is the conversation that Help Scout's description of the webhook shows.
	//go:embed testdata/webhook_conversation.json
	sampleWebhook string
)

const (
	address = "https://example.com/hook"
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"

	token     = "POST /v2/oauth2/token"
	me        = "GET /v2/users/me"
	customers = "GET /v3/customers"
	hooks     = "GET /v2/webhooks"
	hookPage  = "GET /v2/webhooks?page=1"
	addHook   = "POST /v2/webhooks"
)

var credentials = map[string]string{"appId": "example-app-id", "appSecret": "example-app-secret"}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// api answers Help Scout as documented and keeps what it was sent. Its answers and statuses are of a call
// with its query, or of one whatever its query is.
type api struct {
	answers map[string]string
	status  map[string]int
	sent    []string
	bodies  map[string]string
}

func (a *api) RoundTrip(req *http.Request) (*http.Response, error) {
	call, full := req.Method+" "+req.URL.Path, req.Method+" "+req.URL.RequestURI()
	authorization := "Bearer example-token"
	if call == token {
		authorization = ""
	}
	if req.URL.Scheme != "https" || req.URL.Host != "api.helpscout.net" || req.Header.Get("Authorization") != authorization {
		a.sent = append(a.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	a.sent = append(a.sent, full)
	if a.bodies == nil {
		a.bodies = map[string]string{}
	}
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		a.bodies[call] = string(body)
	}
	status, answer := http.StatusOK, `{}`
	switch {
	case call == token:
		answer = `{"token_type":"bearer","access_token":"example-token","expires_in":172800}`
	case req.Method == http.MethodPost:
		status, answer = http.StatusCreated, ""
	case req.Method == http.MethodPut, req.Method == http.MethodDelete:
		status, answer = http.StatusNoContent, ""
	case call == me:
		answer = `{"id":4,"companyId":77}`
	// Help Scout leaves an empty list out.
	case call == customers:
		answer = `{"_links":{}}`
	case call == hooks:
		answer = `{"page":{"number":1,"totalPages":0}}`
	}
	for _, name := range []string{call, full} {
		if known := a.answers[name]; known != "" {
			answer = known
		}
		if set := a.status[name]; set != 0 {
			status = set
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an API of its own.
func each(t *testing.T, open func() *api, run func(t *testing.T, executor integrations.Executor, a *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := open()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(helpscout.New(&http.Client{Transport: a})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, a)
		})
	}
}

func plain() *api { return &api{} }

// answering opens an API that has another answer to one call.
func answering(call, answer string) func() *api {
	return func() *api { return &api{answers: map[string]string{call: answer}} }
}

func account() *v1.Account {
	return &v1.Account{ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, Id: "77", Access: integrations.ByCredentials(credentials)}
}

func check(t *testing.T, executor integrations.Executor, version uint32, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: helpscout.ID, SettingsVersion: version, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

// grant is the request that exchanges the secret of an app for a token.
func grant(credentials map[string]string) string {
	return jsontest.Of(object{"grant_type": "client_credentials", "client_id": credentials["appId"], "client_secret": credentials["appSecret"]})
}

func TestCheckConnection(t *testing.T) {
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	all := []string{token, me, customers, hooks}
	for name, test := range map[string]struct {
		call, answer string
		status       int
		access       v1.CheckState
		issue        v1.IssueKind
		sent         []string
	}{
		"all access":                {"", "", 0, available, 0, all},
		"a wrong secret":            {token, "", 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, all[:1]},
		"a wrong grant":             {token, "", 400, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, all[:1]},
		"no token in the answer":    {token, `{}`, 0, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all[:1]},
		"an inactive user":          {me, "", 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, all[:2]},
		"no such user":              {me, "", 404, unknown, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, all[:2]},
		"no company of the user":    {me, `{"id":4}`, 0, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all[:2]},
		"no directory":              {customers, "", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, all[:3]},
		"no links of the customers": {customers, `{}`, 0, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all[:3]},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				return &api{answers: map[string]string{test.call: test.answer}, status: map[string]int{test.call: test.status}}
			}, func(t *testing.T, executor integrations.Executor, a *api) {
				report := check(t, executor, helpscout.SettingsVersion, credentials)
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				id := ""
				if test.access == available {
					id = "77"
				}
				assert.Equal(t, id, report.GetAccountId())
				assert.Equal(t, test.sent, a.sent)
				jsontest.Same(t, []byte(a.bodies[token]), grant(credentials))
			})
		})
	}
}

func TestACompanyThatIsNoIdIsAnError(t *testing.T) {
	each(t, answering(me, `{"id":4,"companyId":-77}`), func(t *testing.T, executor integrations.Executor, a *api) {
		_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account()})
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{token, me}, a.sent)
	})
}

// Access is proven by the customers, so what the webhooks answer is said of their topic alone.
func TestTheAccessToTheWebhooksIsOfTheirTopic(t *testing.T) {
	for name, test := range map[string]struct {
		answer string
		status int
		want   *v1.ResourceAccess
	}{
		"allowed": {want: &v1.ResourceAccess{Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
		"no right": {status: 403, want: &v1.ResourceAccess{
			Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		}},
		"no page in the answer": {answer: `{}`, want: &v1.ResourceAccess{
			Availability: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			test.want.Id = "conversations"
			each(t, func() *api {
				return &api{answers: map[string]string{hooks: test.answer}, status: map[string]int{hooks: test.status}}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				report := check(t, executor, helpscout.SettingsVersion, credentials)
				assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "77", SubscriptionTopics: []*v1.ResourceAccess{test.want},
				}, report, protocmp.Transform()))
			})
		})
	}
}

func TestAnAppWithoutAnIdOrASecretIsNotCalled(t *testing.T) {
	for name, credentials := range map[string]map[string]string{"no id": {"appSecret": "example-app-secret"}, "no secret": {"appId": "example-app-id"}} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, a *api) {
				report := check(t, executor, helpscout.SettingsVersion, credentials)
				assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, a.sent)
			})
		})
	}
}

func importRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{Account: account(), StreamId: "customers", SyncMode: "all", Checkpoint: []byte(checkpoint), Window: window}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

// imported are the sample customers in their order. The last one was changed at 2026-12-01T11:00:00Z.
func imported() []*v1.ImportOperation {
	customer := func(c *v1.Customer) *v1.ImportOperation {
		return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: c}}
	}
	return []*v1.ImportOperation{
		// Ada has no email subscription and no properties: Help Scout records no consent, and its note is private.
		customer(&v1.Customer{ExternalId: "100", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace"}),
		customer(&v1.Customer{ExternalId: "101", Phone: "+12025550143", FirstName: "Bob"}),
		{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: "102", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}}},
		customer(&v1.Customer{ExternalId: "103", Email: "later@example.com", FirstName: "Later"}),
	}
}

const (
	// cursor is the one that the link of the sample page names.
	cursor     = "eyJpZCI6MTAzfQ=="
	secondPage = customers + "?cursor=eyJpZCI6MTAzfQ%3D%3D"
)

func TestCustomersAreReadToTheEnd(t *testing.T) {
	// An entry without a value is passed over.
	first := jsontest.Edit(t, sampleCustomers, jsontest.Add("/_embedded/customers/0/_embedded/emails/0", object{"id": 9, "value": ""}))
	each(t, func() *api {
		return &api{answers: map[string]string{customers: first, secondPage: `{"_embedded":{"customers":[]},"_links":{}}`}}
	}, func(t *testing.T, executor integrations.Executor, a *api) {
		page := read(t, executor, "", nil)
		assert.Nil(t, page.GetIssue())
		assert.False(t, page.GetComplete())
		assert.Equal(t, cursor, string(page.GetCheckpoint()))
		assert.Empty(t, cmp.Diff(imported(), page.GetOperations(), protocmp.Transform()))
		last := read(t, executor, cursor, nil)
		assert.Nil(t, last.GetIssue())
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetCheckpoint())
		assert.Empty(t, last.GetOperations())
		assert.Equal(t, []string{token, customers, token, secondPage}, a.sent)
	})
}

func TestAWindowBoundsTheRead(t *testing.T) {
	each(t, answering(customers, sampleCustomers), func(t *testing.T, executor integrations.Executor, a *api) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"})
		assert.Nil(t, page.GetIssue())
		// The one changed at the end of the period is left for the next.
		assert.Empty(t, cmp.Diff(imported()[:3], page.GetOperations(), protocmp.Transform()))
		assert.Equal(t, []string{token, customers + "?modifiedSince=2026-12-01T09%3A59%3A59Z"}, a.sent)
	})
}

func TestAWindowWithoutBothItsEndsIsUnsupported(t *testing.T) {
	for name, window := range map[string]*v1.ImportReadWindow{
		"no end":   {UpdatedFrom: "2026-12-01T10:00:00Z"},
		"no start": {UpdatedUntil: "2026-12-01T10:00:00Z"},
		"reversed": {UpdatedFrom: "2026-12-01T11:00:00Z", UpdatedUntil: "2026-12-01T10:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, a *api) {
				page := read(t, executor, "", window)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Empty(t, a.sent)
			})
		})
	}
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		call   string
		status int
		want   v1.IssueKind
		sent   []string
	}{
		"a wrong secret": {token, 401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{token}},
		"no directory":   {customers, 403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{token, customers}},
		"not found":      {customers, 404, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, []string{token, customers}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return &api{status: map[string]int{test.call: test.status}} },
				func(t *testing.T, executor integrations.Executor, a *api) {
					page := read(t, executor, "", nil)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.False(t, page.GetComplete())
					assert.Empty(t, page.GetOperations())
					assert.Equal(t, test.sent, a.sent)
				})
		})
	}
}

func TestABrokenPageIsAnError(t *testing.T) {
	for name, test := range map[string]struct{ page, checkpoint, call string }{
		// A next link that leads to the page just read would be read forever.
		"the cursor of the page read": {sampleCustomers, cursor, secondPage},
		"a next link without a cursor": {
			jsontest.Edit(t, sampleCustomers, jsontest.Replace("/_links/next/href", "https://api.helpscout.net/v3/customers")), cursor, secondPage,
		},
		"a customer without an id": {jsontest.Edit(t, sampleCustomers, jsontest.Remove("/_embedded/customers/0/id")), "", customers},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(customers, test.page), func(t *testing.T, executor integrations.Executor, a *api) {
				_, err := executor.ReadImportPage(t.Context(), importRequest(test.checkpoint, nil))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{token, test.call}, a.sent)
			})
		})
	}
}

// delivery is a callback about an event, signed with a key.
func delivery(key, event, body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha1.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "X-HelpScout-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "X-HelpScout-Event", Values: [][]byte{[]byte(event)}},
		},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return reply
}

func deliver(t *testing.T, executor integrations.Executor, event, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return send(t, executor, delivery(secret, event, body))
}

// verified is the reply to a genuine delivery.
func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
	}
}

// reported fails the test unless a delivery reports the action of a person with these traits. Nothing else is in the
// reply, so none of what people wrote is.
func reported(t *testing.T, reply *v1.VerifyCallbackResponse, action, id, at string, traits, properties object) {
	t.Helper()
	moment, err := time.Parse(time.RFC3339, at)
	require.NoError(t, err)
	// The operations name a phone number only for a person without an email address.
	phone, _ := traits["phone"].(string)
	assert.Empty(t, cmp.Diff(verified(&v1.BusinessEvents{DeliveryId: id, Operations: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: timestamppb.New(moment), Phone: phone,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: timestamppb.New(moment), Phone: phone,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action}},
		},
	}}), reply, protocmp.Transform(),
		protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json"), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
	items := reply.GetBusinessEvents().GetOperations()
	require.Len(t, items, 2)
	jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), jsontest.Of(traits))
	jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(properties))
}

func TestAConversationIsOpenedAndClosed(t *testing.T) {
	for event, want := range map[string]struct{ action, id, at string }{
		"convo.created": {"Conversation Opened", "help-scout:123:opened", "2026-12-01T10:00:00Z"},
		"convo.status":  {"Conversation Closed", "help-scout:123:closed:1796220443", "2026-12-02T14:07:23Z"},
	} {
		t.Run(event, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, a *api) {
				reported(t, deliver(t, executor, event, sampleConversation), want.action, want.id, want.at,
					object{"email": "ada@example.com", "firstName": "Ada", "lastName": "Lovelace"}, object{"channel": "email", "conversationId": "123"})
				again := deliver(t, executor, event, sampleConversation)
				assert.Equal(t, want.id, again.GetBusinessEvents().GetDeliveryId(), "a retry is the same delivery")
				assert.Empty(t, a.sent)
			})
		})
	}
}

func TestAConversationWithoutAChannelIsReportedWithoutOne(t *testing.T) {
	body := jsontest.Edit(t, sampleConversation, jsontest.Remove("/source/type"))
	each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
		reported(t, deliver(t, executor, "convo.created", body), "Conversation Opened", "help-scout:123:opened", "2026-12-01T10:00:00Z",
			object{"email": "ada@example.com", "firstName": "Ada", "lastName": "Lovelace"}, object{"conversationId": "123"})
	})
}

func TestAReopeningIsNotTakenForTheClosingItFollows(t *testing.T) {
	reopened := jsontest.Edit(t, sampleConversation, jsontest.Replace("/status", "active"))
	each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
		first := deliver(t, executor, "convo.status", reopened).GetBusinessEvents().GetDeliveryId()
		second := deliver(t, executor, "convo.status", sampleConversation).GetBusinessEvents().GetDeliveryId()
		assert.NotEmpty(t, first)
		assert.NotEmpty(t, second)
		assert.NotEqual(t, first, second)
	})
}

// The person of each documented shape: the conversation of the API, and the one Help Scout's
// description of the webhook shows, which also names the person "customer" instead of "primaryCustomer".
func TestThePersonOfEachDocumentedShape(t *testing.T) {
	const (
		ada    = "help-scout:123:opened"
		adaAt  = "2026-12-01T10:00:00Z"
		bear   = "help-scout:291938:opened"
		bearAt = "2012-07-23T12:34:12Z"
	)
	named := object{"email": "ada@example.com", "firstName": "Ada", "lastName": "Lovelace"}
	for name, test := range map[string]struct {
		body, id, at string
		traits       object
	}{
		"the API's": {sampleConversation, ada, adaAt, named},
		"the API's under the other name": {jsontest.Edit(t, sampleConversation, jsontest.Remove("/primaryCustomer"),
			jsontest.Add("/customer", object{"id": 238604, "type": "customer", "first": "Ada", "last": "Lovelace", "email": "ada@example.com"})), ada, adaAt, named},
		"the webhook's": {sampleWebhook, bear, bearAt, object{"email": "vbear@example.com", "firstName": "Vernon", "lastName": "Bear"}},
		"by phone": {jsontest.Edit(t, sampleWebhook, jsontest.Remove("/customer/email")), bear, bearAt,
			object{"firstName": "Vernon", "lastName": "Bear", "phone": "800-555-1212"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
				reported(t, deliver(t, executor, "convo.created", test.body), "Conversation Opened", test.id, test.at, test.traits,
					object{"channel": "email", "conversationId": strings.Split(test.id, ":")[1]})
			})
		})
	}
}

func TestWhichEventsAreIgnored(t *testing.T) {
	const (
		opening = "help-scout:123:opened:ignored"
		closing = "help-scout:123:closed:1796220443:ignored"

		draft    = "the conversation is deleted or a draft"
		unclosed = "the conversation is not closed"
		byTeam   = "the conversation was not started by a customer"
		noPerson = "the conversation's customer has no email address or phone number"
		noTime   = "the conversation says no time of it"
	)
	changed := func(changes ...jsontest.Change) string { return jsontest.Edit(t, sampleConversation, changes...) }
	for name, test := range map[string]struct{ event, body, id, reason string }{
		"reopened":                {"convo.status", changed(jsontest.Replace("/status", "active")), closing, unclosed},
		"spam":                    {"convo.created", changed(jsontest.Replace("/status", "spam")), opening, "the conversation is spam"},
		"deleted":                 {"convo.status", changed(jsontest.Replace("/state", "deleted")), closing, draft},
		"a draft":                 {"convo.created", changed(jsontest.Replace("/state", "draft")), opening, draft},
		"a draft, by its flag":    {"convo.created", changed(jsontest.Remove("/state"), jsontest.Add("/isDraft", true)), opening, draft},
		"a draft, as a string":    {"convo.created", changed(jsontest.Remove("/state"), jsontest.Add("/isDraft", "true")), opening, draft},
		"started by the agent":    {"convo.created", changed(jsontest.Replace("/source/via", "user")), opening, byTeam},
		"closed, but the agent's": {"convo.status", changed(jsontest.Replace("/source/via", "user")), closing, byTeam},
		"no email":                {"convo.created", changed(jsontest.Remove("/primaryCustomer/email")), opening, noPerson},
		"no person":               {"convo.created", changed(jsontest.Remove("/primaryCustomer")), opening, noPerson},
		"no email and no phone":   {"convo.created", jsontest.Edit(t, sampleWebhook, jsontest.Remove("/customer/email"), jsontest.Replace("/customer/phone", nil)), "help-scout:291938:opened:ignored", noPerson},
		"no time of its opening":  {"convo.created", changed(jsontest.Remove("/createdAt")), opening, noTime},
		// The id has the zero time of the adapter.
		"no time of closing": {"convo.status", changed(jsontest.Remove("/closedAt")), "help-scout:123:closed:-62135596800:ignored", noTime},
	} {
		t.Run(name, func(t *testing.T) {
			want := verified(&v1.BusinessEvents{DeliveryId: test.id, Operations: []*v1.EventSourceResult{
				{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: test.reason}}},
			}})
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
				assert.Empty(t, cmp.Diff(want, deliver(t, executor, test.event, test.body), protocmp.Transform()))
			})
		})
	}
}

func TestWhichDeliveriesAreNotRead(t *testing.T) {
	unsupported, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	put := delivery(secret, "convo.created", sampleConversation)
	put.Method = http.MethodPut
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"forged":        {delivery("guess", "convo.created", sampleConversation), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another event": {delivery(secret, "convo.merged", sampleConversation), unsupported},
		"a test":        {delivery(secret, "helpscout.test", `{}`), unsupported},
		"no event":      {delivery(secret, "", sampleConversation), malformed},
		"not JSON":      {delivery(secret, "convo.created", `conversation`), malformed},
		"no id":         {delivery(secret, "convo.created", jsontest.Edit(t, sampleConversation, jsontest.Remove("/id"))), malformed},
		"a PUT":         {put, malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := send(t, executor, test.request)
				assert.Equal(t, test.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
				// Anyone can sign with an empty key.
				request := delivery("", "convo.created", sampleConversation)
				request.Settings = settings
				reply := send(t, executor, request)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func subscription(active bool, settings map[string]string) *v1.TopicSubscriptionRequest {
	return &v1.TopicSubscriptionRequest{Account: account(), TopicId: "conversations", Url: address, Active: active, VerificationSettings: settings}
}

// subscribe is the issue of a change of the subscription. The secret is the caller's, so none is answered.
func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) v1.IssueKind {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), subscription(active, settings))
	require.NoError(t, err)
	assert.Empty(t, response.GetVerificationSettings())
	return response.GetIssue().GetKind()
}

var signing = map[string]string{"signingSecret": secret}

// webhooks is a page of the webhooks an account has.
func webhooks(pages int, hooks ...any) string {
	return jsontest.Of(object{"_embedded": object{"webhooks": append(list{}, hooks...)}, "page": object{"number": 1, "totalPages": pages}})
}

func webhook(id int, url, state string) object { return object{"id": id, "url": url, "state": state} }

// written is the body a webhook is created and updated with.
func written() string {
	return jsontest.Of(object{
		"url": address, "events": list{"convo.created", "convo.status"}, "secret": secret, "payloadVersion": "V3", "label": "Sphericon",
	})
}

func TestASubscriptionCreatesAWebhookWithItsSecret(t *testing.T) {
	each(t, answering(hooks, webhooks(1, webhook(9, "https://example.com/other", "enabled"))),
		func(t *testing.T, executor integrations.Executor, a *api) {
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, true, signing))
			assert.Equal(t, []string{token, hookPage, addHook}, a.sent)
			jsontest.Same(t, []byte(a.bodies[addHook]), written())
		})
}

func TestARepeatKeepsOneWebhookAndItsSecret(t *testing.T) {
	present := webhooks(1, webhook(5, address, "disabled"), webhook(6, address, "enabled"), webhook(7, address, "enabled"))
	each(t, answering(hooks, present), func(t *testing.T, executor integrations.Executor, a *api) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, true, signing))
		assert.Equal(t, []string{token, hookPage, "PUT /v2/webhooks/6", "DELETE /v2/webhooks/7", "DELETE /v2/webhooks/5"}, a.sent)
		jsontest.Same(t, []byte(a.bodies["PUT /v2/webhooks/6"]), written())
	})
}

func TestTurningASubscriptionOffRemovesTheWebhooksOfItsAddress(t *testing.T) {
	const nextPage = hooks + "?page=2"
	const emptyPage = hooks + "?page=3"
	// One webhook of the address to a page, and the first is gone by the time it is removed. A page without
	// webhooks is the last, whatever their number of pages is.
	each(t, func() *api {
		return &api{
			answers: map[string]string{
				hookPage:  webhooks(4, webhook(5, address, "enabled")),
				nextPage:  webhooks(4, webhook(6, "https://example.com/other", "enabled"), webhook(7, address, "enabled")),
				emptyPage: webhooks(4),
			},
			status: map[string]int{"DELETE /v2/webhooks/5": 404},
		}
	}, func(t *testing.T, executor integrations.Executor, a *api) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, false, nil))
		assert.Equal(t, []string{token, hookPage, nextPage, emptyPage, "DELETE /v2/webhooks/7", "DELETE /v2/webhooks/5"}, a.sent)
	})
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		call, answer string
		status       int
		issue        v1.IssueKind
		sent         []string
	}{
		"a wrong secret":      {token, "", 401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{token}},
		"no right":            {hooks, "", 403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{token, hookPage}},
		"no page in the list": {hooks, `{}`, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{token, hookPage}},
		"a bad address":       {addHook, "", 400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, []string{token, hookPage, addHook}},
		"a throttled one":     {addHook, "", 429, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{token, hookPage, addHook}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				return &api{answers: map[string]string{test.call: test.answer}, status: map[string]int{test.call: test.status}}
			}, func(t *testing.T, executor integrations.Executor, a *api) {
				assert.Equal(t, test.issue, subscribe(t, executor, true, signing))
				assert.Equal(t, test.sent, a.sent)
			})
		})
	}
}

func TestAWebhookWithoutAnIdIsAnError(t *testing.T) {
	each(t, answering(hooks, webhooks(1, object{"url": address, "state": "enabled"})), func(t *testing.T, executor integrations.Executor, a *api) {
		_, err := executor.SetTopicSubscription(t.Context(), subscription(true, signing))
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{token, hookPage}, a.sent)
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry, a := executor.NewRegistry(), &api{}
	require.NoError(t, registry.Register(helpscout.New(&http.Client{Transport: a})))
	integrationstest.SettingsVersions(t, registry, helpscout.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			a.bodies = nil
			report := check(t, executor, version, example.Account)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "77", report.GetAccountId())
			jsontest.Same(t, []byte(a.bodies[token]), grant(credentials))
		})
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := helpscout.New(nil).Callbacks.VerifyCallback(ctx, &v1.VerifyCallbackRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestAPageWithoutItsList(t *testing.T) {
	for name, test := range map[string]struct {
		body     string
		issue    v1.IssueKind
		complete bool
	}{
		"no links": {`{"_embedded":{"customers":[]}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
		// Help Scout leaves an empty list out.
		"an empty list left out": {`{"_links":{}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
		"an empty list":          {`{"_embedded":{"customers":[]},"_links":{}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(customers, test.body), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "", nil)
				assert.Equal(t, test.issue, page.GetIssue().GetKind())
				assert.Equal(t, test.complete, page.GetComplete())
			})
		})
	}
}
