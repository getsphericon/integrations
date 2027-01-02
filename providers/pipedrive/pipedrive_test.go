package pipedrive_test

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/pipedrive"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	password = "a-long-random-password"
	address  = "https://example.com/hook"
)

// The calls of the adapter.
const (
	getUser     = "GET /v1/users/me"
	getFields   = "GET /api/v2/personFields"
	getPersons  = "GET /api/v2/persons"
	getPerson   = "GET /api/v2/persons/7"
	getStage    = "GET /api/v2/stages/5"
	getPipeline = "GET /api/v2/pipelines/2"
	listHooks   = "GET /v1/webhooks"
	createHook  = "POST /v1/webhooks"
	deleteFirst = "DELETE /v1/webhooks/1"
	deleteOther = "DELETE /v1/webhooks/2"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// reply is an answer of Pipedrive, of the status 200 when it names none and in JSON when it names no media type.
type reply struct {
	status int
	body   string
	media  string
}

// routes answer "METHOD /path" by the query of a request.
type routes map[string]func(query url.Values) reply

func says(body string) func(url.Values) reply { return fixed(reply{body: body}) }

func fixed(r reply) func(url.Values) reply { return func(url.Values) reply { return r } }

// company keeps what it was asked: a call, its query and its body have the same index.
type company struct {
	routes  routes
	calls   []string
	queries []url.Values
	bodies  []string
}

func (c *company) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.Path, ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	expected := req.URL.Scheme == "https" && req.URL.Host == "api.pipedrive.com" && req.Header.Get("X-Api-Token") == "example-api-token"
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	c.calls = append(c.calls, call)
	c.queries = append(c.queries, req.URL.Query())
	c.bodies = append(c.bodies, body)
	r := reply{status: http.StatusTeapot}
	if expected {
		r = reply{status: http.StatusNotFound, body: `{"success":false}`}
		if route := c.routes[call]; route != nil {
			r = route(req.URL.Query())
		}
	}
	return &http.Response{
		StatusCode: cmp.Or(r.status, http.StatusOK), Header: http.Header{"Content-Type": {cmp.Or(r.media, "application/json; charset=utf-8")}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a company of its own.
func each(t *testing.T, answers routes, run func(t *testing.T, executor integrations.Executor, c *company)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			c := &company{routes: answers}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(pipedrive.New(&http.Client{Transport: c})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, c)
		})
	}
}

var token = map[string]string{"apiToken": "example-api-token"}

func connected() *v1.Account {
	return &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)}
}

func personsRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{Account: connected(), StreamId: "persons", SyncMode: "all", Checkpoint: []byte(checkpoint), Window: window}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), personsRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

// assertRefused holds a page to an issue and nothing else.
func assertRefused(t *testing.T, want v1.IssueKind, page *v1.ReadImportPageResponse) {
	t.Helper()
	assert.Equal(t, want, page.GetIssue().GetKind())
	assert.False(t, page.GetComplete())
	assert.Empty(t, page.GetOperations())
}

const fields = `{"data":[
	{"field_name":"Lead Source","field_code":"9dc80c50d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Budget (yearly)","field_code":"aaaa1150d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Интересы","field_code":"bbbb2250d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Empty","field_code":"cccc3350d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Notes","field_code":"dddd4450d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Address","field_code":"ffff6650d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Blank","field_code":"abab7750d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"What this team is interested in now","field_code":"cdcd8850d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Name","field_code":"name","is_custom_field":false}]}`

// firstPage is the query for a page of people.
func firstPage(more url.Values) url.Values {
	query := url.Values{"limit": {"100"}, "include_option_labels": {"true"}, "include_labels": {"true"}}
	for name, values := range more {
		query[name] = values
	}
	return query
}

func TestAPersonIsReadWithTheirFields(t *testing.T) {
	people := jsontest.Of(object{"data": list{
		object{
			"id": 7, "first_name": "Ada", "last_name": "Lovelace", "owner_id": 3,
			"emails": list{object{"value": "old@example.com", "primary": false}, object{"value": "ada@example.com", "primary": true}},
			"phones": list{object{"value": "ext. 12", "primary": true}, object{"value": "+44 20 7946 0958", "primary": false}},
			"labels": list{object{"id": 1, "label": "Hot"}, object{"id": 2, "label": "VIP"}},
			"custom_fields": object{
				"9dc80c50d78a15643bfc4ca79d76156a73a1ca0e": object{"id": 190, "label": "Inbound"},
				"aaaa1150d78a15643bfc4ca79d76156a73a1ca0e": object{"value": 1200.5, "currency": "EUR"},
				"bbbb2250d78a15643bfc4ca79d76156a73a1ca0e": "chess",
				"cccc3350d78a15643bfc4ca79d76156a73a1ca0e": nil,
				"dddd4450d78a15643bfc4ca79d76156a73a1ca0e": strings.Repeat("a", 513),
				"ffff6650d78a15643bfc4ca79d76156a73a1ca0e": object{"value": object{"value": "a part"}},
				"abab7750d78a15643bfc4ca79d76156a73a1ca0e": "",
				"cdcd8850d78a15643bfc4ca79d76156a73a1ca0e": list{object{"id": 1, "label": "Chess"}, object{"id": 2}, object{"id": 3, "label": ""}, object{"id": 4, "label": "Go"}},
				"name": "of a field that is not custom",
				"eeee5550d78a15643bfc4ca79d76156a73a1ca0e": "of a field that is not listed",
			},
		},
		object{"id": 8, "is_deleted": true},
	}, "additional_data": object{"next_cursor": "next-page"}})
	want := &v1.Customer{
		ExternalId: "7", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace",
		Properties: map[string]*structpb.Value{
			"custom.owner_id": structpb.NewStringValue("3"), "custom.labels": structpb.NewStringValue("Hot, VIP"),
			"custom.lead_source_9dc80c": structpb.NewStringValue("Inbound"), "custom.budget_yearly_aaaa11": structpb.NewNumberValue(1200.5),
			"custom.field_bbbb22": structpb.NewStringValue("chess"), "custom.what_this_team_is_interested_in_cdcd88": structpb.NewStringValue("Chess, Go"),
		},
	}
	each(t, routes{getFields: says(fields), getPersons: says(people)}, func(t *testing.T, executor integrations.Executor, c *company) {
		page := read(t, executor, "this-page", nil)
		assert.Nil(t, page.GetIssue())
		assert.False(t, page.GetComplete())
		assert.Equal(t, "next-page", string(page.GetCheckpoint()))
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, gocmp.Diff(want, page.GetOperations()[0].GetCustomer(), protocmp.Transform()))
		assert.Equal(t, []string{getFields, getPersons}, c.calls)
		assert.Equal(t, []url.Values{{"limit": {"500"}}, firstPage(url.Values{"cursor": {"this-page"}})}, c.queries)
	})
}

func TestTheFieldsAreReadToTheirLastPage(t *testing.T) {
	fieldsOf := func(code, next string) string {
		return jsontest.Of(object{
			"data":            list{object{"field_name": "Plan", "field_code": code, "is_custom_field": true}},
			"additional_data": object{"next_cursor": next},
		})
	}
	answers := routes{
		getFields: func(query url.Values) reply {
			if query.Get("cursor") == "more" {
				return reply{body: fieldsOf("bbbb22", "")}
			}
			return reply{body: fieldsOf("aaaa11", "more")}
		},
		getPersons: says(`{"data":[{"id":7,"custom_fields":{"aaaa11":"gold","bbbb22":true}}]}`),
	}
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *company) {
		page := read(t, executor, "", nil)
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, gocmp.Diff(map[string]*structpb.Value{
			"custom.plan_aaaa11": structpb.NewStringValue("gold"), "custom.plan_bbbb22": structpb.NewBoolValue(true),
		}, page.GetOperations()[0].GetCustomer().GetProperties(), protocmp.Transform()))
	})
}

func TestAnAnswerThatCannotBeGoneOnFromFails(t *testing.T) {
	const same = `{"data":[],"additional_data":{"next_cursor":"this-page"}}`
	for name, test := range map[string]struct {
		fields, persons string
		calls           []string
	}{
		"the same page of people":   {fields, same, []string{getFields, getPersons}},
		"the same page of fields":   {same, `{"data":[]}`, []string{getFields, getFields}},
		"a person without an id":    {fields, `{"data":[{"first_name":"Ada"}]}`, []string{getFields, getPersons}},
		"a person of a negative id": {fields, `{"data":[{"id":-7}]}`, []string{getFields, getPersons}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{getFields: says(test.fields), getPersons: says(test.persons)}, func(t *testing.T, executor integrations.Executor, c *company) {
				_, err := executor.ReadImportPage(t.Context(), personsRequest("this-page", nil))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.calls, c.calls)
			})
		})
	}
}

func TestChangesAreBoundedByWholeSeconds(t *testing.T) {
	each(t, routes{getFields: says(`{"data":[]}`), getPersons: says(`{"data":[]}`)}, func(t *testing.T, executor integrations.Executor, c *company) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		assert.Nil(t, page.GetIssue())
		assert.True(t, page.GetComplete())
		assert.Equal(t, []string{getFields, getPersons}, c.calls)
		assert.Equal(t, firstPage(url.Values{
			"updated_since": {"2026-12-01T10:00:00Z"}, "updated_until": {"2026-12-01T11:00:01Z"}, "sort_by": {"update_time"},
		}), c.queries[1])
	})
}

func TestAPeriodThatIsNoneIsNotAskedFor(t *testing.T) {
	const moment = "2026-12-01T10:00:00Z"
	for name, window := range map[string]*v1.ImportReadWindow{
		"no start": {UpdatedUntil: moment}, "no end": {UpdatedFrom: moment}, "empty": {UpdatedFrom: moment, UpdatedUntil: moment},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *company) {
				assertRefused(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, read(t, executor, "", window))
				assert.Empty(t, c.calls)
			})
		})
	}
}

func TestMarketingStatus(t *testing.T) {
	subscribed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
	unsubscribed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	for name, test := range map[string]struct {
		status, email string
		want          *v1.EmailSubscription
	}{
		"subscribed":               {"subscribed", "ada@example.com", subscribed},
		"unsubscribed":             {"unsubscribed", "ada@example.com", unsubscribed},
		"never asked":              {"no_consent", "ada@example.com", nil},
		"archived":                 {"archived", "ada@example.com", nil},
		"subscribed at no address": {"subscribed", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{
				getFields: says(`{"data":[{"field_name":"Marketing status","field_code":"marketing_status","is_custom_field":false}]}`),
				getPersons: says(jsontest.Of(object{"data": list{
					object{"id": 7, "emails": list{object{"value": test.email, "primary": true}}, "marketing_status": test.status},
				}})),
			}, func(t *testing.T, executor integrations.Executor, c *company) {
				page := read(t, executor, "", nil)
				require.Len(t, page.GetOperations(), 1)
				assert.Empty(t, gocmp.Diff(test.want, page.GetOperations()[0].GetCustomer().GetEmailSubscription(), protocmp.Transform()))
				assert.Equal(t, firstPage(url.Values{"include_fields": {"marketing_status"}}), c.queries[1])
			})
		})
	}
}

// A token that goes on after a 429 is refused with a page of HTML, which must not end an import or an
// event as a missing permission would.
func TestARefusalOfTheEdgeIsThrottling(t *testing.T) {
	edge := fixed(reply{status: 403, body: `<html>Forbidden</html>`, media: "text/html"})
	each(t, routes{getFields: edge, getPersons: edge, getPerson: edge}, func(t *testing.T, executor integrations.Executor, c *company) {
		assertRefused(t, v1.IssueKind_ISSUE_KIND_THROTTLED, read(t, executor, "", nil))
		reply, err := resolve(t, executor, reported(t, executor, deal("create", "open", 7, nil)))
		require.NoError(t, err)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, reply.GetIssue().GetKind())
		assert.Nil(t, reply.GetResult())
		assert.Equal(t, []string{getFields, getPerson}, c.calls)
	})
}

func TestARefusedReadOfPeople(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"revoked token": {401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no permission": {403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":     {429, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"down":          {502, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		for _, call := range []string{getFields, getPersons} {
			t.Run(name+" of "+call, func(t *testing.T) {
				answers := routes{getFields: says(fields), getPersons: says(`{"data":[]}`)}
				answers[call] = fixed(reply{status: test.status, body: `{"success":false}`})
				each(t, answers, func(t *testing.T, executor integrations.Executor, c *company) {
					assertRefused(t, test.want, read(t, executor, "", nil))
					assert.Equal(t, call, c.calls[len(c.calls)-1])
				})
			})
		}
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) v1.IssueKind {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: connected(), TopicId: "deals", Url: address, Active: active, VerificationSettings: settings,
	})
	require.NoError(t, err)
	return reply.GetIssue().GetKind()
}

func TestDealSubscription(t *testing.T) {
	const other = "https://example.com/other"
	hook := func(id int, url string, changes object) object {
		row := object{
			"id": id, "subscription_url": url, "event_object": "deal", "is_active": 1,
			"http_auth_user": "sphericon", "http_auth_password": password,
		}
		for name, value := range changes {
			row[name] = value
		}
		return row
	}
	replaced := []string{listHooks, createHook, deleteFirst}
	for name, test := range map[string]struct {
		hooks  list
		active bool
		want   []string
	}{
		"the first":                   {list{}, true, []string{listHooks, createHook}},
		"created beside another's":    {list{hook(1, other, nil)}, true, []string{listHooks, createHook}},
		"kept":                        {list{hook(1, address, nil)}, true, []string{listHooks}},
		"kept, active in words":       {list{hook(1, address, object{"is_active": true})}, true, []string{listHooks}},
		"replaced for a new secret":   {list{hook(1, address, object{"http_auth_password": "old"})}, true, replaced},
		"replaced for another user":   {list{hook(1, address, object{"http_auth_user": "someone"})}, true, replaced},
		"replaced for another object": {list{hook(1, address, object{"event_object": "person"})}, true, replaced},
		"replaced once switched off":  {list{hook(1, address, object{"is_active": 0})}, true, replaced},
		"a second one removed":        {list{hook(1, address, nil), hook(2, address, nil)}, true, []string{listHooks, deleteOther}},
		"removed":                     {list{hook(1, address, nil), hook(2, other, nil)}, false, []string{listHooks, deleteFirst}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{
				listHooks: says(jsontest.Of(object{"data": test.hooks})), createHook: fixed(reply{status: http.StatusCreated, body: `{}`}),
				deleteFirst: says(`{}`), deleteOther: says(`{}`),
			}, func(t *testing.T, executor integrations.Executor, c *company) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, test.active, map[string]string{"webhookPassword": password}))
				require.Equal(t, test.want, c.calls)
				if created := slices.Index(c.calls, createHook); created >= 0 {
					jsontest.Same(t, []byte(c.bodies[created]), jsontest.Of(object{
						"name": "Sphericon", "subscription_url": address, "event_action": "*", "event_object": "deal",
						"http_auth_user": "sphericon", "http_auth_password": password, "version": "2.0",
					}))
				}
			})
		})
	}
}

func TestASubscriptionIsRemovedWithoutItsPassword(t *testing.T) {
	present := says(jsontest.Of(object{"data": list{object{"id": 1, "subscription_url": address}}}))
	each(t, routes{listHooks: present, deleteFirst: says(`{}`)}, func(t *testing.T, executor integrations.Executor, c *company) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, false, nil))
		assert.Equal(t, []string{listHooks, deleteFirst}, c.calls)
	})
}

func TestASubscriptionThatIsNotMade(t *testing.T) {
	secret := map[string]string{"webhookPassword": password}
	for name, test := range map[string]struct {
		settings map[string]string
		list     reply
		want     v1.IssueKind
		calls    []string
	}{
		"without a password": {nil, reply{body: `{"data":[]}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, nil},
		// A webhook made now could be a second one.
		"without the list of webhooks": {secret, reply{body: `{"success":true}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{listHooks}},
		"a refused list":               {secret, reply{status: 403, body: `{}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{listHooks}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{listHooks: fixed(test.list), createHook: says(`{}`)}, func(t *testing.T, executor integrations.Executor, c *company) {
				assert.Equal(t, test.want, subscribe(t, executor, true, test.settings))
				assert.Equal(t, test.calls, c.calls)
			})
		})
	}
}

func basic(user, secret string) []byte {
	return []byte("Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret)))
}

func callback(secret, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookPassword": password},
		Headers: []*v1.CallbackHeader{
			{Name: "Content-Type", Values: [][]byte{[]byte("application/json")}},
			{Name: "Authorization", Values: [][]byte{basic("sphericon", secret)}},
		},
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

// reported is the one deal change that a callback names.
func reported(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	reply := verify(t, executor, callback(password, body))
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	require.Len(t, reply.GetBusinessEvents().GetNotificationReferences(), 1)
	return reply.GetBusinessEvents().GetNotificationReferences()[0]
}

// deal is a webhook about a deal with a person, or with nobody when it is nil. The fields of previous have changed.
func deal(action, status string, person any, previous object) string {
	return jsontest.Of(object{
		"meta": object{"action": action, "entity": "deal", "attempt": 1}, "previous": previous,
		"data": object{
			"id": 12, "person_id": person, "stage_id": 5, "pipeline_id": 2, "value": 300, "currency": "EUR", "status": status,
			"title": "Secret plan", "update_time": "2026-12-01T10:00:00Z",
		},
	})
}

func TestWhichChangesOfADealAreReported(t *testing.T) {
	for name, test := range map[string]struct {
		body, kind string
		person     int
		won, left  bool
	}{
		"created":        {body: deal("create", "open", 7, nil), kind: "created", person: 7},
		"added as won":   {body: deal("create", "won", 7, nil), kind: "created", person: 7, won: true},
		"stage":          {body: deal("change", "open", 7, object{"stage_id": 4}), kind: "stage", person: 7},
		"stage of a won": {body: deal("change", "won", 7, object{"stage_id": 4}), kind: "stage", person: 7},
		"won":            {body: deal("change", "won", 7, object{"status": "open", "stage_id": 4}), kind: "won", person: 7, won: true},
		"won all along":  {body: deal("change", "won", 7, object{"status": "won"}), kind: "won", person: 7, won: true},
		"lost":           {body: deal("change", "lost", 7, object{"status": "open"}), kind: "lost", person: 7},
		"a won reopened": {body: deal("change", "open", 7, object{"status": "won"}), kind: "reopened", person: 7, left: true},
		"won, then lost": {body: deal("change", "lost", 7, object{"status": "won"}), kind: "lost", person: 7, left: true},
		"left by nobody": {body: deal("change", "open", nil, object{"status": "won"}), kind: "reopened", left: true},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *company) {
				reply := verify(t, executor, callback(password, test.body))
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
				assert.EqualValues(t, http.StatusNoContent, reply.GetAcknowledgement().GetStatusCode())
				reference := reported(t, executor, test.body)
				assert.Empty(t, gocmp.Diff(&v1.NotificationReference{Kind: test.kind, Id: "12"}, reference, protocmp.Transform(),
					protocmp.IgnoreFields(&v1.NotificationReference{}, "facts", "delivery_id")))
				// The facts are kept, so they name nobody and nothing of the deal that is not used.
				facts := object{"p": test.person, "s": 5, "l": 2, "v": 300, "c": "EUR", "t": "2026-12-01T10:00:00Z"}
				if test.won {
					facts["w"] = true
				}
				if test.left {
					facts["x"] = true
				}
				jsontest.Same(t, reference.GetFacts(), jsontest.Of(facts))

				retry := reported(t, executor, jsontest.Edit(t, test.body, jsontest.Replace("/meta/attempt", 2)))
				assert.NotEmpty(t, reference.GetDeliveryId())
				assert.Equal(t, reference.GetDeliveryId(), retry.GetDeliveryId(), "a retry is another delivery")
			})
		})
	}
}

func TestACallbackThatReportsNoChange(t *testing.T) {
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	created := deal("create", "open", 7, nil)
	// edited is the adding of a deal with one change.
	edited := func(change jsontest.Change) *v1.VerifyCallbackRequest {
		return callback(password, jsontest.Edit(t, created, change))
	}
	// authorized is the adding of a deal with other values of the header.
	authorized := func(values ...[]byte) *v1.VerifyCallbackRequest {
		req := callback(password, created)
		req.Headers[1].Values = values
		return req
	}
	got := callback(password, created)
	got.Method = http.MethodGet
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		want    v1.CallbackOutcome
	}{
		"a lost reopened":      {callback(password, deal("change", "open", 7, object{"status": "lost"})), unsupported},
		"another edit":         {callback(password, deal("change", "open", 7, object{"title": "Old"})), unsupported},
		"no person":            {callback(password, deal("create", "open", nil, nil)), unsupported},
		"deleted":              {callback(password, `{"meta":{"action":"delete","entity":"deal"},"data":null,"previous":{"id":12}}`), unsupported},
		"deleted, with data":   {callback(password, deal("delete", "open", 7, object{"stage_id": 4})), unsupported},
		"not a deal":           {edited(jsontest.Replace("/meta/entity", "person")), unsupported},
		"a wrong password":     {callback("guess", created), unauthentic},
		"a wrong user":         {authorized(basic("someone", password)), unauthentic},
		"no password":          {authorized(), unauthentic},
		"two passwords":        {authorized(basic("sphericon", password), basic("sphericon", password)), unauthentic},
		"not JSON":             {callback(password, `deal`), malformed},
		"not a POST":           {got, malformed},
		"a deal without an id": {edited(jsontest.Remove("/data/id")), malformed},
		"a negative person":    {edited(jsontest.Replace("/data/person_id", -7)), malformed},
		"at no time":           {edited(jsontest.Remove("/data/update_time")), malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *company) {
				reply := verify(t, executor, test.request)
				assert.Equal(t, test.want, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookPassword": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *company) {
				// Anyone can send an empty password.
				req := callback("", deal("create", "open", 7, nil))
				req.Settings = settings
				reply := verify(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

// A deal that nobody has changed yet has the time it was added alone.
func TestADealIsDatedByItsAddingUntilItChanges(t *testing.T) {
	body := jsontest.Edit(t, deal("create", "open", 7, nil), jsontest.Replace("/data/update_time", nil), jsontest.Add("/data/add_time", "2026-11-30T09:00:00Z"))
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *company) {
		jsontest.Same(t, reported(t, executor, body).GetFacts(), `{"p":7,"s":5,"l":2,"v":300,"c":"EUR","t":"2026-11-30T09:00:00Z"}`)
	})
}

func TestEachChangeOfADealIsADeliveryOfItsOwn(t *testing.T) {
	moved := deal("change", "open", 7, object{"stage_id": 4})
	changes := map[string]string{
		"a move":         moved,
		"a later one":    jsontest.Edit(t, moved, jsontest.Replace("/data/update_time", "2026-12-01T10:00:05Z")),
		"to another one": jsontest.Edit(t, moved, jsontest.Replace("/data/stage_id", 6)),
		"a winning":      deal("change", "won", 7, object{"status": "open"}),
	}
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *company) {
		seen := map[string]string{}
		for name, body := range changes {
			id := reported(t, executor, body).GetDeliveryId()
			assert.NotContains(t, seen, id, "%s is taken for %s", name, seen[id])
			seen[id] = name
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: connected(), Reference: reference})
}

// known has the person, the stage and the pipeline of a deal.
func known() routes {
	return routes{
		getPerson: says(`{"data":{"id":7,"first_name":"Ada","emails":[{"value":"ada@example.com","primary":true}]}}`),
		getStage:  says(`{"data":{"name":"Contract"}}`), getPipeline: says(`{"data":{"name":"Sales"}}`),
	}
}

// saying is the Track of a change of the deal at the time of its webhook, without its properties.
func saying(action, message string) *v1.EventSourceResult {
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: changed,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action}},
	}
}

var (
	changed = timestamppb.New(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	// withoutJSON leaves out of a comparison the documents that are compared on their own.
	withoutJSON = []gocmp.Option{
		protocmp.Transform(),
		protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json"), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json"),
	}
)

func TestADealEventIsAboutItsPerson(t *testing.T) {
	const message = "12:won:2026-12-01T10:00:00Z"
	track := saying("Deal Won", message)
	track.GetTrack().Deal = &v1.EventSourceTrack_DealWon{DealWon: &v1.DealWon{ExternalId: "12", WonAt: changed, Amount: "300", Currency: "EUR"}}
	// The person is named by email alone: an id of Pipedrive's could be taken for one of the caller's.
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: changed,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
	}
	each(t, known(), func(t *testing.T, executor integrations.Executor, _ *company) {
		reply, err := resolve(t, executor, reported(t, executor, deal("change", "won", 7, object{"status": "open"})))
		require.NoError(t, err)
		assert.Nil(t, reply.GetIssue())
		items := reply.GetOperations().GetItems()
		require.Len(t, items, 2)
		assert.Empty(t, gocmp.Diff([]*v1.EventSourceResult{identify, track}, items, withoutJSON...))
		jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
		jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"currency":"EUR","dealId":"12","pipeline":"Sales","stage":"Contract","value":300}`)
	})
}

func TestADealEventWithoutItsPerson(t *testing.T) {
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	operations := func(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
	}
	unavailable := &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	// That a deal left Won is told all the same, about nobody.
	left := saying("Deal Reopened", "12:reopened:2026-12-01T10:00:00Z")
	left.GetTrack().Deal = &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: "12", LeftAt: changed}}
	for name, test := range map[string]struct {
		person    reply
		won, left *v1.ResolveNotificationResponse
	}{
		"without an email": {reply{body: `{"data":{"id":7}}`}, operations(&v1.EventSourceResult{
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "the deal's person has no email address"}},
		}), operations(left)},
		"deleted":                 {reply{status: 404, body: `{}`}, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), operations(left)},
		"out of the user's sight": {reply{status: 403, body: `{}`}, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), operations(left)},
		"while Pipedrive is down": {reply{status: 502, body: `{}`}, unavailable, unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			answers := known()
			answers[getPerson] = fixed(test.person)
			each(t, answers, func(t *testing.T, executor integrations.Executor, c *company) {
				won, err := resolve(t, executor, reported(t, executor, deal("change", "won", 7, object{"status": "open"})))
				require.NoError(t, err)
				assert.Empty(t, gocmp.Diff(test.won, won, withoutJSON...))
				reopened, err := resolve(t, executor, reported(t, executor, deal("change", "open", 7, object{"status": "won"})))
				require.NoError(t, err)
				assert.Empty(t, gocmp.Diff(test.left, reopened, withoutJSON...))
				assert.Equal(t, []string{getPerson, getPerson}, c.calls)
			})
		})
	}
}

func TestAStageThatCannotBeNamed(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"gone":                    {404, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"out of the user's sight": {403, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"while Pipedrive is down": {502, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			answers := known()
			answers[getStage] = fixed(reply{status: test.status, body: `{}`})
			each(t, answers, func(t *testing.T, executor integrations.Executor, _ *company) {
				reply, err := resolve(t, executor, reported(t, executor, deal("create", "open", 7, nil)))
				require.NoError(t, err)
				assert.Equal(t, test.want, reply.GetIssue().GetKind())
				if test.want != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					assert.Nil(t, reply.GetResult())
					return
				}
				items := reply.GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"currency":"EUR","dealId":"12","pipeline":"Sales","value":300}`)
			})
		})
	}
}

func TestAReferenceThatIsNoneOfOursIsNotRead(t *testing.T) {
	const facts = `{"p":7,"s":5,"l":2,"v":300,"c":"EUR","t":"2026-12-01T10:00:00Z"}`
	for name, reference := range map[string]*v1.NotificationReference{
		"another kind":           {Kind: "deleted", Id: "12", Facts: []byte(facts)},
		"an id that is none":     {Kind: "created", Id: "deal", Facts: []byte(facts)},
		"an id of zero":          {Kind: "created", Id: "0", Facts: []byte(facts)},
		"facts that are no JSON": {Kind: "created", Id: "12", Facts: []byte("deal")},
		"facts of no moment":     {Kind: "created", Id: "12", Facts: []byte(`{"p":7,"t":"yesterday"}`)},
		"a deal of nobody":       {Kind: "created", Id: "12", Facts: []byte(`{"t":"2026-12-01T10:00:00Z"}`)},
		"a negative person":      {Kind: "created", Id: "12", Facts: []byte(`{"p":-7,"t":"2026-12-01T10:00:00Z"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, known(), func(t *testing.T, executor integrations.Executor, c *company) {
				reference.DeliveryId = "12:created:5:2026-12-01T10:00:00Z"
				_, err := resolve(t, executor, reference)
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Empty(t, c.calls)
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, version uint32, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: version, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func TestCheckConnection(t *testing.T) {
	const (
		unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
		unknown     = v1.CheckState_CHECK_STATE_UNKNOWN
	)
	refused := func(state v1.CheckState, issue v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: state, Issue: &v1.Issue{Kind: issue}}
	}
	for name, test := range map[string]struct {
		user reply
		want *v1.CheckConnectionResponse
	}{
		"available": {reply{body: `{"data":{"id":1,"company_id":42}}`},
			&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "42"}},
		"revoked token":     {reply{status: 401, body: `{}`}, refused(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"no permission":     {reply{status: 403, body: `{}`}, refused(unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"throttled":         {reply{status: 429, body: `{}`}, refused(unknown, v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"down":              {reply{status: 502, body: `{}`}, refused(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"without a company": {reply{body: `{"data":{"id":1}}`}, refused(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{getUser: fixed(test.user)}, func(t *testing.T, executor integrations.Executor, c *company) {
				report := check(t, executor, pipedrive.SettingsVersion, token)
				assert.Empty(t, gocmp.Diff(test.want, report, protocmp.Transform()))
				assert.Equal(t, []string{getUser}, c.calls)
			})
		})
	}
}

func TestAnAccountWithoutATokenIsNotCalled(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, c *company) {
		report := check(t, executor, pipedrive.SettingsVersion, nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
		req := personsRequest("", nil)
		req.Account.Access = integrations.ByCredentials(nil)
		page, err := executor.ReadImportPage(t.Context(), req)
		require.NoError(t, err)
		assertRefused(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, page)
		assert.Empty(t, c.calls)
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	saved := &company{routes: routes{getUser: says(`{"data":{"id":1,"company_id":42}}`)}}
	require.NoError(t, registry.Register(pipedrive.New(&http.Client{Transport: saved})))
	integrationstest.SettingsVersions(t, registry, pipedrive.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report := check(t, executor, version, example.Account)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "42", report.GetAccountId())
		})
}

func TestAPageWithoutItsPeopleIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		fields, persons string
		want            v1.IssueKind
	}{
		"empty": {fields, `{"success":true,"data":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		// Pipedrive may write an empty list so.
		"null":           {fields, `{"success":true,"data":null}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"missing":        {fields, `{"success":true}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"missing fields": {`{"success":true}`, `{"data":[]}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"null fields":    {`{"success":true,"data":null}`, `{"data":[]}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{getFields: says(test.fields), getPersons: says(test.persons)}, func(t *testing.T, executor integrations.Executor, _ *company) {
				page := read(t, executor, "", nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
				assert.Empty(t, page.GetOperations())
			})
		})
	}
}

func TestARefusedCursorStartsTheListingOver(t *testing.T) {
	for name, status := range map[string]int{"refused": 400, "not found": 404} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{getFields: says(fields), getPersons: func(query url.Values) reply {
				if query.Has("cursor") {
					return reply{status: status, body: `{"success":false}`}
				}
				return reply{body: `{"data":[]}`}
			}}, func(t *testing.T, executor integrations.Executor, c *company) {
				page := read(t, executor, "gone", nil)
				assert.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				require.Equal(t, []string{getFields, getPersons, getPersons}, c.calls)
				assert.Equal(t, firstPage(url.Values{"cursor": {"gone"}}), c.queries[1])
				assert.Equal(t, firstPage(nil), c.queries[2])
			})
		})
	}
	t.Run("a first page that is refused stays a refusal", func(t *testing.T) {
		refused := fixed(reply{status: 400, body: `{"success":false}`})
		each(t, routes{getFields: says(fields), getPersons: refused}, func(t *testing.T, executor integrations.Executor, c *company) {
			assertRefused(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, read(t, executor, "", nil))
			assert.Equal(t, []string{getFields, getPersons}, c.calls)
		})
	})
}

func TestWonDeals(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(t *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		status := func(won bool) string {
			if won {
				return "won"
			}
			return "open"
		}
		last, before := history.Moves[len(history.Moves)-1], false
		if len(history.Moves) > 1 {
			before = history.Moves[len(history.Moves)-2].Won
		}
		previous := object{"stage_id": 4}
		if last.Won != before {
			previous = object{"status": status(before)}
		}
		updated, pipeline := last.At, 2
		if last.Elsewhere {
			previous, pipeline = object{"stage_id": 4, "pipeline_id": 2}, 3
		}
		if history.Edited {
			previous, updated = object{"value": 1200}, updated.Add(time.Hour)
		}
		var person, currency any = 7, nil
		if history.Nobody {
			person = nil
		}
		if history.Currency != "" {
			currency = history.Currency
		}
		// The webhook says all of the deal that the adapter takes, so the moves made later show nowhere.
		body := jsontest.Edit(t, deal("change", status(last.Won), person, previous),
			jsontest.Replace("/data/pipeline_id", pipeline), jsontest.Replace("/data/value", json.Number(cmp.Or(history.Amount, "0"))),
			jsontest.Replace("/data/currency", currency), jsontest.Replace("/data/update_time", updated.Format(time.RFC3339)))
		return integrationstest.DealReport{
			Provider: pipedrive.New(&http.Client{Transport: &company{routes: known()}}), Callback: callback(password, body),
			Resolve: &v1.ResolveNotificationRequest{Account: connected()},
		}
	})
}

func TestADealAddedAsWonIsWon(t *testing.T) {
	each(t, known(), func(t *testing.T, executor integrations.Executor, _ *company) {
		reply, err := resolve(t, executor, reported(t, executor, deal("create", "won", 7, nil)))
		require.NoError(t, err)
		require.Len(t, reply.GetOperations().GetItems(), 2)
		track := reply.GetOperations().GetItems()[1].GetTrack()
		assert.Equal(t, "Deal Created", track.GetAction())
		assert.Equal(t, "300", track.GetDealWon().GetAmount())
	})
}

func TestADealWithoutACurrencyNamesNone(t *testing.T) {
	body := jsontest.Edit(t, deal("create", "open", 7, nil), jsontest.Replace("/data/currency", nil))
	each(t, known(), func(t *testing.T, executor integrations.Executor, _ *company) {
		reply, err := resolve(t, executor, reported(t, executor, body))
		require.NoError(t, err)
		require.Len(t, reply.GetOperations().GetItems(), 2)
		jsontest.Same(t, reply.GetOperations().GetItems()[1].GetTrack().GetPropertiesJson(),
			`{"dealId":"12","pipeline":"Sales","stage":"Contract","value":300}`)
	})
}
