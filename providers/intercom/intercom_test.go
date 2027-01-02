package intercom_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/getsphericon/integrations/providers/intercom"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	secret    = "example-client-secret"
	workspace = "a86dr8yl"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// api answers "METHOD /path?query" and keeps the requests it was sent.
type api struct {
	host    string
	answers map[string]string
	status  map[string]int
	sent    []string
	bodies  []string
}

func (a *api) RoundTrip(req *http.Request) (*http.Response, error) {
	host := a.host
	if host == "" {
		host = "api.intercom.io"
	}
	if req.URL.Scheme != "https" || req.URL.Host != host || req.Header.Get("Authorization") != "Bearer example-access-token" ||
		req.Header.Get("Intercom-Version") != "2.15" {
		a.sent = append(a.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + req.URL.RequestURI()
	a.sent = append(a.sent, call)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		a.bodies = append(a.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{"type":"error.list","errors":[{"code":"not_found"}]}`
	if known, ok := a.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := a.status[call]; set != 0 {
		status = set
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
			require.NoError(t, registry.Register(intercom.New(&http.Client{Transport: a})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, a)
		})
	}
}

func silent() *api { return &api{} }

// answering opens an API that knows one answer.
func answering(call, answer string) func() *api {
	return func() *api { return &api{answers: map[string]string{call: answer}} }
}

func credentialsOf(region, token string) map[string]string {
	return map[string]string{"region": region, "accessToken": token}
}

func account() *v1.Account {
	return &v1.Account{
		ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion, Id: workspace,
		Access: integrations.ByCredentials(credentialsOf("us", "example-access-token")),
	}
}

func check(t *testing.T, executor integrations.Executor, version uint32, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: version, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

const (
	me       = "GET /me"
	contacts = "GET /contacts?per_page=1"
	app      = `{"type":"admin","id":"991267459","app":{"type":"app","id_code":"a86dr8yl","region":"US"}}`
	noOne    = `{"type":"list","data":[]}`
)

func working() map[string]string { return map[string]string{me: app, contacts: noOne} }

func TestCheckConnection(t *testing.T) {
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		call, answer string
		status       int
		access       v1.CheckState
		issue        v1.IssueKind
		sent         []string
	}{
		"accepted":               {me, app, 0, available, 0, []string{me, contacts}},
		"a refused token":        {me, app, 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{me}},
		"a missing scope":        {contacts, noOne, 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{me, contacts}},
		"throttled":              {me, app, 429, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{me}},
		"while Intercom is down": {me, app, 503, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{me}},
		"no workspace named":     {me, `{"app":{}}`, 0, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{me}},
		"no list of contacts":    {contacts, `{"type":"list"}`, 0, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{me, contacts}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				a := &api{answers: working(), status: map[string]int{test.call: test.status}}
				a.answers[test.call] = test.answer
				return a
			}, func(t *testing.T, executor integrations.Executor, a *api) {
				report := check(t, executor, intercom.SettingsVersion, credentialsOf("us", "example-access-token"))
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				id := ""
				if test.access == available {
					id = workspace
				}
				assert.Equal(t, id, report.GetAccountId())
				assert.Equal(t, test.sent, a.sent)
			})
		})
	}
}

func TestEachRegionHasItsHost(t *testing.T) {
	for region, host := range map[string]string{"us": "api.intercom.io", "eu": "api.eu.intercom.io", "au": "api.au.intercom.io"} {
		t.Run(region, func(t *testing.T) {
			each(t, func() *api { return &api{host: host, answers: working()} }, func(t *testing.T, executor integrations.Executor, a *api) {
				report := check(t, executor, intercom.SettingsVersion, credentialsOf(region, "example-access-token"))
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Equal(t, []string{me, contacts}, a.sent)
			})
		})
	}
}

func TestAnAccountWithoutARegionOrATokenIsNotCalled(t *testing.T) {
	for name, credentials := range map[string]map[string]string{
		"an unknown region": credentialsOf("example.com", "example-access-token"), "no token": credentialsOf("us", ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, a *api) {
				report := check(t, executor, intercom.SettingsVersion, credentials)
				assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, a.sent)
			})
		})
	}
}

const search = "POST /contacts/search"

func importRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{Account: account(), StreamId: "contacts", SyncMode: "all", Checkpoint: []byte(checkpoint), Window: window}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

// searched is the body of a search, newest first: what it asks for and how it is paged.
func searched(query, pagination object) string {
	return jsontest.Of(object{"query": query, "sort": object{"field": "updated_at", "order": "descending"}, "pagination": pagination})
}

func imported(customer *v1.Customer, role string) *v1.ImportOperation {
	customer.Properties = map[string]*structpb.Value{"custom.role": structpb.NewStringValue(role)}
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

func TestContactsAreRead(t *testing.T) {
	// A visitor is not a person Intercom knows, so it is none of the contacts to import.
	const page = `{"type":"list","data":[
		{"type":"contact","id":"5ba682d23d7cf92bef87bfd4","role":"user","email":"ada@example.com","phone":"+44 20 7946 0958","name":"Ada Lovelace","language_override":"en","unsubscribed_from_emails":false},
		{"type":"contact","id":"b","role":"lead","email":"bob@example.com","name":" Bob  Stone ","unsubscribed_from_emails":true},
		{"type":"contact","id":"c","role":"user","email":"cyd@example.com","marked_email_as_spam":true},
		{"type":"contact","id":"d","role":"lead","name":"Anonymous"},
		{"type":"contact","id":"e","role":"user","phone":"+1 202 555 0143","unsubscribed_from_emails":true},
		{"type":"contact","id":"f","role":"visitor","email":"eve@example.com"}],
		"pages":{"type":"pages","next":{"per_page":150,"starting_after":"next-page"}}}`
	refused := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	want := []*v1.ImportOperation{
		imported(&v1.Customer{
			ExternalId: "5ba682d23d7cf92bef87bfd4", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace", Locale: "en",
		}, "user"),
		imported(&v1.Customer{ExternalId: "b", Email: "bob@example.com", FirstName: "Bob", LastName: "Stone", EmailSubscription: refused}, "lead"),
		imported(&v1.Customer{ExternalId: "c", Email: "cyd@example.com", EmailSubscription: refused}, "user"),
		// A lead with no way to reach them is named.
		{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: "d", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}}},
		imported(&v1.Customer{ExternalId: "e", Phone: "+12025550143"}, "user"),
	}
	each(t, answering(search, page), func(t *testing.T, executor integrations.Executor, a *api) {
		first := read(t, executor, "", nil)
		assert.Nil(t, first.GetIssue())
		assert.False(t, first.GetComplete())
		assert.Equal(t, "next-page", string(first.GetCheckpoint()))
		assert.Empty(t, cmp.Diff(want, first.GetOperations(), protocmp.Transform()))
		read(t, executor, "page-2", nil)
		assert.Equal(t, []string{search, search}, a.sent)
		require.Len(t, a.bodies, 2)
		everyone := object{"field": "updated_at", "operator": ">", "value": 0}
		jsontest.Same(t, []byte(a.bodies[0]), searched(everyone, object{"per_page": 150}))
		jsontest.Same(t, []byte(a.bodies[1]), searched(everyone, object{"per_page": 150, "starting_after": "page-2"}))
	})
}

var (
	from  = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	until = time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
)

// windowOf is a window of changes between two times.
func windowOf(from, until time.Time) *v1.ImportReadWindow {
	return &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339Nano), UpdatedUntil: until.Format(time.RFC3339Nano)}
}

// windowed is the query of a search for the window, widened by two days beyond what is read back.
func windowed() object {
	return object{"operator": "AND", "value": list{
		object{"field": "updated_at", "operator": ">", "value": from.Add(-10*time.Minute - 48*time.Hour).Unix()},
		object{"field": "updated_at", "operator": "<", "value": until.Add(48 * time.Hour).Unix()},
	}}
}

// row is a user changed at a time.
func row(id string, at time.Time) object {
	return object{"id": id, "role": "user", "email": id + "@example.com", "updated_at": at.Unix()}
}

// pageOf is a page of these contacts. The cursor of the next is empty after the last one.
func pageOf(next string, rows ...any) string {
	pages := object{"type": "pages"}
	if next != "" {
		pages["next"] = object{"starting_after": next}
	}
	return jsontest.Of(object{"data": append(list{}, rows...), "pages": pages})
}

// idsOf are the ids of the customers of a page.
func idsOf(page *v1.ReadImportPageResponse) []string {
	return lo.Map(page.GetOperations(), func(operation *v1.ImportOperation, _ int) string {
		return operation.GetCustomer().GetExternalId()
	})
}

// The search is widened by two days, so that neither reading of Intercom's date filter leaves a gap,
// and the answer is cut to the window, reaching back for what the search showed late.
func TestAWindowIsReadWithoutAGap(t *testing.T) {
	back := from.Add(-10 * time.Minute)
	page := pageOf("", row("after", until), row("last", until.Add(-time.Second)), row("late", back), row("before", back.Add(-time.Second)))
	each(t, answering(search, page), func(t *testing.T, executor integrations.Executor, a *api) {
		// Intercom keeps whole seconds, so a part of one cuts nothing off.
		got := read(t, executor, "", windowOf(from.Add(time.Second/2), until))
		assert.Nil(t, got.GetIssue())
		assert.True(t, got.GetComplete())
		assert.Equal(t, []string{"last", "late"}, idsOf(got))
		require.Len(t, a.bodies, 1)
		jsontest.Same(t, []byte(a.bodies[0]), searched(windowed(), object{"per_page": 150}))
	})
}

func TestAWindowWithoutBothItsEndsIsUnsupported(t *testing.T) {
	for name, window := range map[string]*v1.ImportReadWindow{
		"no end":   {UpdatedFrom: from.Format(time.RFC3339)},
		"no start": {UpdatedUntil: until.Format(time.RFC3339)},
		"reversed": windowOf(until, from),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(search, pageOf("")), func(t *testing.T, executor integrations.Executor, a *api) {
				page := read(t, executor, "", window)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Empty(t, a.sent)
			})
		})
	}
}

// Rows come newest first, so the first one older than the window's start ends the read, whatever
// pages Intercom still offers.
func TestAWindowEndsAtTheFirstOlderContact(t *testing.T) {
	recent, old := row("new", from), row("old", from.Add(-time.Hour))
	for name, test := range map[string]struct {
		page       string
		checkpoint string
		window     *v1.ImportReadWindow
		complete   bool
		next       string
		ids        []string
		body       string
	}{
		"an older contact": {
			pageOf("next-page", recent, old), "", windowOf(from, until), true, "", []string{"new"}, searched(windowed(), object{"per_page": 150}),
		},
		"a whole import has no start to end at": {
			pageOf("next-page", recent, old), "", nil, false, "next-page", []string{"new", "old"},
			searched(object{"field": "updated_at", "operator": ">", "value": 0}, object{"per_page": 150}),
		},
		"no older contact yet": {
			pageOf("next-page", recent), "this-page", windowOf(from, until), false, "next-page", []string{"new"},
			searched(windowed(), object{"per_page": 150, "starting_after": "this-page"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(search, test.page), func(t *testing.T, executor integrations.Executor, a *api) {
				got := read(t, executor, test.checkpoint, test.window)
				assert.Nil(t, got.GetIssue())
				assert.Equal(t, test.complete, got.GetComplete())
				assert.Equal(t, test.next, string(got.GetCheckpoint()))
				assert.Equal(t, test.ids, idsOf(got))
				require.Len(t, a.bodies, 1)
				jsontest.Same(t, []byte(a.bodies[0]), test.body)
			})
		})
	}
}

func TestABrokenPageIsAnError(t *testing.T) {
	for name, page := range map[string]string{
		"a contact without an id":     pageOf("next-page", row("", from)),
		"the cursor of the page read": pageOf("this-page", row("new", from)),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(search, page), func(t *testing.T, executor integrations.Executor, a *api) {
				_, err := executor.ReadImportPage(t.Context(), importRequest("this-page", nil))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{search}, a.sent)
			})
		})
	}
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"a refused token":        {401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a missing scope":        {403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":              {429, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"while Intercom is down": {500, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return &api{status: map[string]int{search: test.status}} },
				func(t *testing.T, executor integrations.Executor, a *api) {
					page := read(t, executor, "", nil)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.False(t, page.GetComplete())
					assert.Empty(t, page.GetOperations())
					assert.Equal(t, []string{search}, a.sent)
				})
		})
	}
}

// callback is a request to a source, without a signature when it is empty.
func callback(method, signature, body string) *v1.VerifyCallbackRequest {
	request := &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion}, Method: method, Url: "https://example.com/hook", Body: []byte(body),
		Settings: map[string]string{"clientSecret": secret},
	}
	if signature != "" {
		request.Headers = []*v1.CallbackHeader{{Name: "X-Hub-Signature", Values: [][]byte{[]byte(signature)}}}
	}
	return request
}

func send(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return reply
}

func sign(key, body string) string {
	mac := hmac.New(sha1.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	return "sha1=" + hex.EncodeToString(mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return send(t, executor, callback(http.MethodPost, sign(secret, body), body))
}

// reference is the one that a genuine delivery of the body names.
func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	reply := deliver(t, executor, body)
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	assert.EqualValues(t, http.StatusOK, reply.GetAcknowledgement().GetStatusCode())
	references := reply.GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

const (
	noteID = "notif_78c122d0"
	// happened is the time of the notifications.
	happened = 1392731331
)

func note(topic, item string) string {
	return jsontest.Of(object{
		"type": "notification_event", "app_id": workspace, "id": noteID, "topic": topic, "delivery_attempts": 1,
		"first_sent_at": 1392731392, "created_at": happened, "data": object{"type": "notification_event_data", "item": json.RawMessage(item)},
	})
}

const (
	talk = `{"type":"conversation","id":"147","title":"private title","source":{"type":"email","subject":"private subject","body":"private body",
		"author":{"type":"user","id":"5ba682d2","email":"ada@example.com"}},"contacts":{"type":"contact.list","contacts":[{"type":"contact","id":"5ba682d2"}]}}`
	ticket = `{"type":"ticket","id":"200","category":"Customer","ticket_attributes":{"_default_title_":"private title"},
		"contacts":{"type":"contact.list","contacts":[{"type":"contact","id":"5ba682d2"}]}}`
)

// nested is the item of a closed ticket, which has the ticket one level down.
func nested() string {
	return jsontest.Of(object{"type": "notification_event_data", "ticket": json.RawMessage(ticket)})
}

func TestWhichNotificationsAreReported(t *testing.T) {
	for name, test := range map[string]struct{ body, kind, id string }{
		"a conversation opened": {note("conversation.user.created", talk), "opened", "147"},
		"a conversation closed": {note("conversation.admin.closed", talk), "closed", "147"},
		"a conversation that names its author alone": {
			note("conversation.user.created", jsontest.Edit(t, talk, jsontest.Replace("/contacts/contacts", list{}))), "opened", "147",
		},
		"a conversation that names a lead alone": {
			note("conversation.user.created", jsontest.Edit(t, talk, jsontest.Replace("/contacts/contacts", list{}), jsontest.Replace("/source/author/type", "lead"))),
			"opened", "147",
		},
		"a ticket without a category": {note("ticket.created", jsontest.Edit(t, ticket, jsontest.Remove("/category"))), "opened", "200"},
		"a ticket opened":             {note("ticket.created", ticket), "opened", "200"},
		"a ticket closed":             {note("ticket.closed", nested()), "closed", "200"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, a *api) {
				named := reference(t, executor, test.body)
				// No person is named before the contact is read.
				assert.Empty(t, cmp.Diff(&v1.NotificationReference{Kind: test.kind, Id: test.id, DeliveryId: noteID}, named,
					protocmp.Transform(), protocmp.IgnoreFields(&v1.NotificationReference{}, "facts")))
				var facts object
				require.NoError(t, json.Unmarshal(named.GetFacts(), &facts))
				assert.NotEmpty(t, facts)
				for name, value := range facts {
					assert.NotContains(t, fmt.Sprint(value), "private", name)
					assert.NotContains(t, fmt.Sprint(value), "@", name)
				}
				retry := jsontest.Edit(t, test.body, jsontest.Replace("/delivery_attempts", 2))
				assert.Equal(t, noteID, reference(t, executor, retry).GetDeliveryId(), "a retry is the same delivery")
				assert.Empty(t, a.sent)
			})
		})
	}
}

func TestWhichNotificationsAreNotRead(t *testing.T) {
	unsupported, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	created := note("ticket.created", ticket)
	for name, test := range map[string]struct {
		body    string
		outcome v1.CallbackOutcome
	}{
		"a ticket of the team": {jsontest.Edit(t, created, jsontest.Replace("/data/item/category", "Back-office")), unsupported},
		"the test ping":        {`{"type":"notification_event","topic":"ping","data":{"item":{"type":"ping"}}}`, unsupported},
		"a reply":              {note("conversation.user.replied", talk), unsupported},
		"not JSON":             {`ping`, malformed},
		"no id":                {jsontest.Edit(t, created, jsontest.Remove("/id")), malformed},
		"no topic":             {jsontest.Edit(t, created, jsontest.Remove("/topic")), malformed},
		"no time":              {jsontest.Edit(t, created, jsontest.Remove("/created_at")), malformed},
		"no ticket":            {jsontest.Edit(t, created, jsontest.Replace("/data/item", "200")), malformed},
		"no id of the ticket":  {jsontest.Edit(t, created, jsontest.Remove("/data/item/id")), malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := deliver(t, executor, test.body)
				assert.Equal(t, test.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestAConversationOfNoOnePersonIsIgnored(t *testing.T) {
	for name, changes := range map[string][]jsontest.Change{
		"several contacts":     {jsontest.Replace("/contacts/contacts", list{object{"id": "5ba682d2"}, object{"id": "other"}})},
		"written by the team":  {jsontest.Replace("/contacts/contacts", list{}), jsontest.Replace("/source/author/type", "admin")},
		"an id that is a path": {jsontest.Replace("/contacts/contacts", list{object{"id": "../me"}})},
	} {
		t.Run(name, func(t *testing.T) {
			body := note("conversation.admin.closed", jsontest.Edit(t, talk, changes...))
			want := &v1.BusinessEvents{DeliveryId: noteID, Operations: []*v1.EventSourceResult{
				{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "the conversation names no one person"}}},
			}}
			each(t, silent, func(t *testing.T, executor integrations.Executor, _ *api) {
				assert.Empty(t, cmp.Diff(want, deliver(t, executor, body).GetBusinessEvents(), protocmp.Transform()))
			})
		})
	}
}

func TestForgedAndUnsignedNotificationsAreRefused(t *testing.T) {
	body := note("ticket.created", ticket)
	for name, signature := range map[string]string{
		"unsigned": "", "another secret": sign("guess", body), "another body": sign(secret, body+" "), "no digest": "sha1=00",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := send(t, executor, callback(http.MethodPost, signature, body))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetResult())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body := note("ticket.created", ticket)
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"clientSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, _ *api) {
				// Anyone can sign with an empty key.
				request := callback(http.MethodPost, sign("", body), body)
				request.Settings = settings
				reply := send(t, executor, request)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetResult())
			})
		})
	}
}

func TestOnlyAPostCarriesANotification(t *testing.T) {
	body := note("ticket.created", ticket)
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    *v1.VerifyCallbackResponse
	}{
		// The check of the address before it is saved is not signed and carries nothing.
		"the check of the address": {callback(http.MethodHead, "", ""), &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result:  &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{StatusCode: http.StatusOK}},
		}},
		"a signed PUT": {callback(http.MethodPut, sign(secret, body), body), &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, _ *api) {
				assert.Empty(t, cmp.Diff(test.want, send(t, executor, test.request), protocmp.Transform()))
			})
		})
	}
}

const person = "GET /contacts/5ba682d2"

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: account(), Reference: reference})
	require.NoError(t, err)
	return reply
}

// Each object has facts of its own, and the person is named by email alone.
func TestAnEventIsAboutItsContact(t *testing.T) {
	const contact = `{"type":"contact","id":"5ba682d2","role":"lead","email":"ada@example.com","name":"Ada"}`
	at := timestamppb.New(time.Unix(happened, 0))
	for topic, test := range map[string]struct {
		item, action string
		properties   object
	}{
		"conversation.user.created": {talk, "Conversation Opened", object{"conversationId": "147", "channel": "email"}},
		"conversation.admin.closed": {talk, "Conversation Closed", object{"conversationId": "147", "channel": "email"}},
		"ticket.created":            {ticket, "Ticket Opened", object{"ticketId": "200"}},
		"ticket.closed":             {nested(), "Ticket Closed", object{"ticketId": "200"}},
	} {
		t.Run(topic, func(t *testing.T) {
			each(t, answering(person, contact), func(t *testing.T, executor integrations.Executor, a *api) {
				reply := resolve(t, executor, reference(t, executor, note(topic, test.item)))
				assert.Nil(t, reply.GetIssue())
				items := reply.GetOperations().GetItems()
				assert.Empty(t, cmp.Diff([]*v1.EventSourceResult{
					{
						Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: noteID, OccurredAt: at,
						Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
					},
					{
						Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: noteID, OccurredAt: at,
						Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: test.action}},
					},
				}, items, protocmp.Transform(),
					protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json"), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
				require.Len(t, items, 2)
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(test.properties))
				assert.Equal(t, []string{person}, a.sent)
			})
		})
	}
}

func TestAnEventWhoseContactCannotBeNamed(t *testing.T) {
	const (
		notFound = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		denied   = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED
		noEmail  = "the conversation's contact has no email address"
	)
	for name, test := range map[string]struct {
		contact string
		status  int
		want    *v1.ResolveNotificationResponse
	}{
		"without an email":        {`{"id":"5ba682d2","role":"user"}`, 0, skipped(noEmail)},
		"no user and no lead":     {`{"id":"5ba682d2","role":"visitor","email":"ada@example.com"}`, 0, skipped(noEmail)},
		"an answer of no contact": {`{}`, 0, refused(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"merged":                  {`{}`, 410, ignored(notFound)},
		"deleted":                 {`{}`, 404, ignored(notFound)},
		"out of the app's sight":  {`{}`, 403, ignored(denied)},
		"throttled":               {`{}`, 429, refused(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"a refused token":         {`{}`, 401, refused(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				return &api{answers: map[string]string{person: test.contact}, status: map[string]int{person: test.status}}
			}, func(t *testing.T, executor integrations.Executor, a *api) {
				reply := resolve(t, executor, reference(t, executor, note("conversation.admin.closed", talk)))
				assert.Empty(t, cmp.Diff(test.want, reply, protocmp.Transform()))
				assert.Equal(t, []string{person}, a.sent)
			})
		})
	}
}

func skipped(reason string) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	}}}
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func refused(kind v1.IssueKind) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind}}
}

func TestAReferenceTheAdapterDidNotMakeIsAnError(t *testing.T) {
	facts := func(object, contact string) []byte {
		return []byte(jsontest.Of(map[string]string{"o": object, "p": contact, "c": "email", "t": "2014-02-18T13:48:51Z"}))
	}
	for name, test := range map[string]struct {
		kind, id string
		facts    []byte
	}{
		"a contact that is a path":      {"opened", "147", facts("conversation", "../me")},
		"a conversation that is a path": {"opened", "../147", facts("conversation", "5ba682d2")},
		"another kind":                  {"moved", "147", facts("conversation", "5ba682d2")},
		"another object":                {"opened", "147", facts("company", "5ba682d2")},
		"no facts":                      {"opened", "147", nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, silent, func(t *testing.T, executor integrations.Executor, a *api) {
				_, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
					Account: account(), Reference: &v1.NotificationReference{Kind: test.kind, Id: test.id, DeliveryId: noteID, Facts: test.facts},
				})
				require.ErrorContains(t, err, "failed")
				assert.Empty(t, a.sent)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	// The saved account is kept in Europe.
	require.NoError(t, registry.Register(intercom.New(&http.Client{Transport: &api{host: "api.eu.intercom.io", answers: working()}})))
	integrationstest.SettingsVersions(t, registry, intercom.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report := check(t, executor, version, example.Account)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, workspace, report.GetAccountId())
		})
}

func TestAPageWithoutItsListIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body     string
		issue    v1.IssueKind
		complete bool
	}{
		"empty":   {`{"data":[],"pages":{}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
		"missing": {`{"pages":{}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
		"null":    {`{"data":null,"pages":{}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(search, test.body), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "", nil)
				assert.Equal(t, test.issue, page.GetIssue().GetKind())
				assert.Equal(t, test.complete, page.GetComplete())
			})
		})
	}
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := intercom.New(nil).Callbacks.VerifyCallback(ctx, &v1.VerifyCallbackRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}
