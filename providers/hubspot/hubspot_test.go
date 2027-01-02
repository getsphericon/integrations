package hubspot_test

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/hubspot"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The calls of the adapter.
const (
	getDetails     = "GET /account-info/2026-09/details"
	listContacts   = "GET /crm/objects/2026-09/contacts"
	searchContacts = "POST /crm/objects/2026-09/contacts/search"
	readContacts   = "POST /crm/objects/2026-09/contacts/batch/read"
	getProperties  = "GET /crm/properties/2026-09/contacts"
	getTypes       = "GET /communication-preferences/2026-09/definitions"
	// A slash of the address is no part of the path.
	getStatuses = "GET /communication-preferences/2026-09/statuses/ada%2Fnews+1@example.com"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// reply is an answer of HubSpot, of the status 200 when it names none.
type reply struct {
	status int
	body   string
}

// routes answer "METHOD /path", the path as it was written, by the query and the body of a request.
type routes map[string]func(query url.Values, body string) reply

func says(status int, body string) func(url.Values, string) reply {
	return func(url.Values, string) reply { return reply{status, body} }
}

// with is the routes with one of them answering otherwise.
func with(answers routes, call string, status int, body string) routes {
	changed := maps.Clone(answers)
	changed[call] = says(status, body)
	return changed
}

// account is a HubSpot account that keeps what it was asked: a call, its query and its body have the same index.
type account struct {
	routes  routes
	key     string
	calls   []string
	queries []url.Values
	bodies  []string
}

func (a *account) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.EscapedPath(), ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	expected := req.URL.Scheme == "https" && req.URL.Host == "api.hubapi.com" && req.Header.Get("Authorization") == "Bearer "+a.key
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	a.calls = append(a.calls, call)
	a.queries = append(a.queries, req.URL.Query())
	a.bodies = append(a.bodies, body)
	r := reply{status: http.StatusTeapot}
	if expected {
		r = reply{http.StatusNotFound, `{}`}
		if route := a.routes[call]; route != nil {
			r = route(req.URL.Query(), body)
		}
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return &http.Response{StatusCode: r.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

// bodyOf is the body of the one request of a call.
func (a *account) bodyOf(t *testing.T, call string) []byte {
	t.Helper()
	require.Equal(t, 1, count(a.calls, call), "%s in %v", call, a.calls)
	return []byte(a.bodies[slices.Index(a.calls, call)])
}

func count(calls []string, call string) int {
	return len(slices.DeleteFunc(slices.Clone(calls), func(one string) bool { return one != call }))
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, answers routes, run func(t *testing.T, executor integrations.Executor, hub *account)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			hub := &account{routes: answers, key: "example-key"}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(hubspot.New(&http.Client{Transport: hub})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, hub)
		})
	}
}

// oneContact is an account whose only contact has the properties and the history of its opt-out.
func oneContact(properties object, optOuts ...any) routes {
	return routes{
		listContacts: says(200, `{"results":[{"id":"501"}]}`),
		readContacts: says(200, jsontest.Of(object{"status": "COMPLETE", "results": list{object{
			"id": "501", "properties": properties, "propertiesWithHistory": object{"hs_email_optout": append(list{}, optOuts...)},
		}}})),
		getProperties: says(200, `{"results":[
			{"name":"email","type":"string","hubspotDefined":true},
			{"name":"plan","type":"enumeration","hubspotDefined":false},
			{"name":"seats","type":"number","hubspotDefined":false},
			{"name":"vip","type":"bool"},
			{"name":"size","type":"number"},
			{"name":"notes","type":"string"},
			{"name":"segment","type":"string"},
			{"name":"paid","type":"bool"},
			{"name":"no name of a property","type":"string"},
			{"name":"map","type":"object_coordinates"}]}`),
		getTypes: says(200, `{"status":"COMPLETE","results":[
			{"id":"11","name":"Newsletter","isActive":true},{"id":"12","name":"One to One","isActive":true},
			{"id":"13","name":"Twice","isActive":true},{"id":"14","name":"Twice","isActive":true},{"id":"15","name":"Retired","isActive":false}]}`),
	}
}

// contactsRequest asks for the first page of the contacts.
func contactsRequest() *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{
			ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Id: "42",
			Access: integrations.ByCredentials(map[string]string{"serviceKey": "example-key"}),
		},
		StreamId: "contacts", SyncMode: "all",
	}
}

func read(t *testing.T, executor integrations.Executor, change func(*v1.ReadImportPageRequest)) *v1.ReadImportPageResponse {
	t.Helper()
	req := contactsRequest()
	if change != nil {
		change(req)
	}
	page, err := executor.ReadImportPage(t.Context(), req)
	require.NoError(t, err)
	return page
}

// oneCustomer is the only contact of a page.
func oneCustomer(t *testing.T, page *v1.ReadImportPageResponse) *v1.Customer {
	t.Helper()
	require.Nil(t, page.GetIssue())
	require.Len(t, page.GetOperations(), 1)
	customer := page.GetOperations()[0].GetCustomer()
	require.NotNil(t, customer)
	return customer
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

// assertRefused holds a page to an issue and nothing else.
func assertRefused(t *testing.T, want v1.IssueKind, page *v1.ReadImportPageResponse) {
	t.Helper()
	assert.Equal(t, want, page.GetIssue().GetKind())
	assert.False(t, page.GetComplete())
	assert.Empty(t, page.GetOperations())
}

func TestAContactIsReadWithItsFields(t *testing.T) {
	answers := with(oneContact(object{
		"email": "ada@example.com", "phone": "+1 (202) 555-0144", "firstname": "Ada", "lastname": "Lovelace", "hs_language": "en-us",
		"lifecyclestage": "customer", "hubspot_owner_id": "77", "plan": "gold", "seats": "12", "vip": "true", "map": "1,2", "hs_email_optout": nil,
		"size": "large", "segment": "", "paid": "perhaps", "notes": strings.Repeat("a", 1025),
	}), listContacts, 200, `{"results":[{"id":"501"}],"paging":{"next":{"after":"502"}}}`)
	want := &v1.Customer{
		ExternalId: "501", Email: "ada@example.com", Phone: "+12025550144", FirstName: "Ada", LastName: "Lovelace", Locale: "en-us",
		Properties: map[string]*structpb.Value{
			"custom.lifecyclestage": structpb.NewStringValue("customer"), "custom.hubspot_owner_id": structpb.NewStringValue("77"),
			"custom.plan": structpb.NewStringValue("gold"), "custom.seats": structpb.NewNumberValue(12), "custom.vip": structpb.NewBoolValue(true),
		},
	}
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint = []byte("500") })
		assert.False(t, page.GetComplete())
		assert.Equal(t, "502", string(page.GetCheckpoint()))
		assert.Empty(t, cmp.Diff(want, oneCustomer(t, page), protocmp.Transform()))
		assert.Equal(t, []string{listContacts, getProperties, readContacts}, hub.calls)
		assert.Equal(t, url.Values{"limit": {"25"}, "after": {"500"}}, hub.queries[0])
		jsontest.Same(t, hub.bodyOf(t, readContacts), jsontest.Of(object{
			"inputs": list{object{"id": "501"}},
			"properties": list{
				"email", "phone", "mobilephone", "firstname", "lastname", "hs_language", "hs_email_optout", "lifecyclestage", "hubspot_owner_id",
				"plan", "seats", "vip", "size", "notes", "segment", "paid", "map",
			},
			"propertiesWithHistory": list{"hs_email_optout"},
		}))
	})
}

// HubSpot asks to come back later, so the import must not stop for good.
func TestALockedRecordAndAMovingAccountPass(t *testing.T) {
	for name, status := range map[string]int{"locked": 423, "moving": 477} {
		t.Run(name, func(t *testing.T) {
			answers := with(oneContact(object{"email": "ada@example.com"}), listContacts, status, `{}`)
			each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
				assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, read(t, executor, nil))
				assert.Equal(t, []string{listContacts}, hub.calls)
			})
		})
	}
}

// A number typed by hand must not cost the account its contact.
func TestAnInternationalPhoneIsPreferred(t *testing.T) {
	for name, test := range map[string]struct {
		properties object
		want       string
	}{
		"only a national one": {object{"phone": "(202) 555-0144"}, "(202) 555-0144"},
		"a mobile one":        {object{"phone": "555-0144", "mobilephone": "+44 20 7946 0958"}, "+442079460958"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneContact(test.properties), func(t *testing.T, executor integrations.Executor, _ *account) {
				assert.Equal(t, test.want, oneCustomer(t, read(t, executor, nil)).GetPhone())
			})
		})
	}
}

func TestEmailSubscription(t *testing.T) {
	const (
		setup    = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		answered = "2026-05-01T10:00:00Z"
	)
	record := func(status, basis string) reply {
		return reply{body: jsontest.Of(object{"status": "COMPLETE", "results": list{
			object{"subscriptionId": 12, "status": "SUBSCRIBED", "timestamp": "2026-01-01T00:00:00Z"},
			object{"subscriptionId": 11, "status": status, "legalBasis": basis, "timestamp": answered},
		}})}
	}
	recorded := timestamppb.New(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	agreed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, RecordedAt: recorded}
	refused := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, RecordedAt: recorded}
	// The opt-out that stands is the last one.
	optOuts := list{
		object{"value": "true", "timestamp": "2026-04-03T10:00:00Z"},
		object{"value": "false", "timestamp": "2026-04-04T10:00:00Z"},
		object{"value": "true", "timestamp": "2026-03-01T10:00:00Z"},
	}
	optedOut := &v1.EmailSubscription{
		State: refused.GetState(), RecordedAt: timestamppb.New(time.Date(2026, 4, 3, 10, 0, 0, 0, time.UTC)),
	}
	typed, asked := []string{getTypes}, []string{getTypes, getStatuses}
	for name, test := range map[string]struct {
		subscriptionType, optOut string
		history                  list
		statuses                 reply
		want                     *v1.EmailSubscription
		issue                    v1.IssueKind
		// calls are those about the subscription.
		calls []string
	}{
		"agreed":                       {subscriptionType: "Newsletter", statuses: record("SUBSCRIBED", "CONSENT_WITH_NOTICE"), want: agreed, calls: asked},
		"agreed outside the GDPR":      {subscriptionType: "Newsletter", statuses: record("SUBSCRIBED", "NON_GDPR"), want: agreed, calls: asked},
		"agreed without a basis":       {subscriptionType: " Newsletter ", statuses: record("SUBSCRIBED", ""), want: agreed, calls: asked},
		"subscribed by the account":    {subscriptionType: "Newsletter", statuses: record("SUBSCRIBED", "LEGITIMATE_INTEREST_CLIENT"), calls: asked},
		"unsubscribed":                 {subscriptionType: "Newsletter", statuses: record("UNSUBSCRIBED", ""), want: refused, calls: asked},
		"never asked":                  {subscriptionType: "Newsletter", statuses: record("NOT_SPECIFIED", ""), calls: asked},
		"an address HubSpot refuses":   {subscriptionType: "Newsletter", statuses: reply{400, `{}`}, calls: asked},
		"an address without a status":  {subscriptionType: "Newsletter", statuses: reply{404, `{}`}, calls: asked},
		"opted out of all email":       {subscriptionType: "Newsletter", optOut: "true", history: optOuts, statuses: record("SUBSCRIBED", ""), want: optedOut, calls: typed},
		"opted out, no type named":     {optOut: "true", history: optOuts, statuses: reply{403, `{}`}, want: optedOut},
		"opted out at no known time":   {optOut: "true", want: &v1.EmailSubscription{State: refused.GetState()}},
		"no type named":                {statuses: reply{403, `{}`}},
		"the key may not read it":      {subscriptionType: "Newsletter", statuses: reply{403, `{}`}, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, calls: asked},
		"throttled":                    {subscriptionType: "Newsletter", statuses: reply{429, `{}`}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED, calls: asked},
		"an answer without statuses":   {subscriptionType: "Newsletter", statuses: reply{200, `{}`}, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, calls: asked},
		"a type HubSpot does not have": {subscriptionType: "Unknown", issue: setup, calls: typed},
		"a type no longer active":      {subscriptionType: "Retired", issue: setup, calls: typed},
		"a name of two types":          {subscriptionType: "Twice", issue: setup, calls: typed},
	} {
		t.Run(name, func(t *testing.T) {
			answers := with(oneContact(object{"email": "ada/news+1@example.com", "hs_email_optout": test.optOut}, test.history...),
				getStatuses, test.statuses.status, test.statuses.body)
			each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
				page := read(t, executor, func(req *v1.ReadImportPageRequest) {
					if test.subscriptionType != "" {
						req.Parameters = map[string]string{"subscriptionType": test.subscriptionType}
					}
				})
				assert.Equal(t, append([]string{listContacts, getProperties, readContacts}, test.calls...), hub.calls)
				if slices.Contains(test.calls, getStatuses) {
					assert.Equal(t, url.Values{"channel": {"EMAIL"}}, hub.queries[len(hub.queries)-1])
				}
				if test.issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					assertRefused(t, test.issue, page)
					return
				}
				assert.Empty(t, cmp.Diff(test.want, oneCustomer(t, page).GetEmailSubscription(), protocmp.Transform()))
			})
		})
	}
}

func TestAContactWithoutAnAddressHasNoSubscription(t *testing.T) {
	for name, optOut := range map[string]string{"opted out": "true", "not opted out": "false"} {
		t.Run(name, func(t *testing.T) {
			each(t, oneContact(object{"email": nil, "hs_email_optout": optOut}), func(t *testing.T, executor integrations.Executor, hub *account) {
				page := read(t, executor, func(req *v1.ReadImportPageRequest) {
					req.Parameters = map[string]string{"subscriptionType": "Newsletter"}
				})
				assert.Nil(t, oneCustomer(t, page).GetEmailSubscription())
				assert.Equal(t, []string{listContacts, getProperties, readContacts, getTypes}, hub.calls)
			})
		})
	}
}

// period is an hour a read of changes is asked for.
var period = struct{ from, until time.Time }{
	time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC),
}

func ofPeriod(req *v1.ReadImportPageRequest) {
	req.Window = &v1.ImportReadWindow{UpdatedFrom: period.from.Format(time.RFC3339Nano), UpdatedUntil: period.until.Format(time.RFC3339Nano)}
}

// search is the request for a page of the records whose property says that they changed in the period.
func search(property string) string {
	bound := func(operator string, at time.Time) object {
		return object{"propertyName": property, "operator": operator, "value": strconv.FormatInt(at.UnixMilli(), 10)}
	}
	return jsontest.Of(object{
		"filterGroups": list{object{"filters": list{bound("GTE", period.from), bound("LT", period.until)}}},
		"sorts":        list{object{"propertyName": property, "direction": "ASCENDING"}},
		"properties":   list{property}, "limit": 25,
	})
}

func changedAt(id int, at time.Time) object {
	return object{"id": strconv.Itoa(id), "properties": object{"lastmodifieddate": at.UTC().Format(time.RFC3339Nano)}}
}

// changes is an account whose contacts changed at the given moments, in milliseconds. It searches as
// HubSpot does: a filter on the moment, an order by it and a page by offset.
func changes(moments []int64) routes {
	answers := oneContact(object{})
	delete(answers, listContacts)
	answers[searchContacts] = func(_ url.Values, body string) reply {
		var asked struct {
			FilterGroups []struct {
				Filters []struct {
					Operator string
					Value    int64 `json:",string"`
				}
			}
			Limit int
			After int `json:",string"`
		}
		if json.Unmarshal([]byte(body), &asked) != nil || len(asked.FilterGroups) != 1 {
			return reply{400, `{}`}
		}
		bounds := map[string]int64{}
		for _, filter := range asked.FilterGroups[0].Filters {
			bounds[filter.Operator] = filter.Value
		}
		rows := lo.FilterMap(moments, func(moment int64, id int) (any, bool) {
			return changedAt(id, time.UnixMilli(moment)), moment >= bounds["GTE"] && moment < bounds["LT"]
		})
		end := min(asked.After+asked.Limit, len(rows))
		page := object{"results": rows[min(asked.After, end):end]}
		if end < len(rows) {
			page["paging"] = object{"next": object{"after": strconv.Itoa(end)}}
		}
		return reply{body: jsontest.Of(page)}
	}
	answers[readContacts] = func(_ url.Values, body string) reply {
		var asked struct{ Inputs []struct{ ID string } }
		_ = json.Unmarshal([]byte(body), &asked)
		rows := lo.Map(asked.Inputs, func(input struct{ ID string }, _ int) any {
			return object{"id": input.ID, "properties": object{}}
		})
		return reply{207, jsontest.Of(object{"results": rows})}
	}
	return answers
}

func TestChangesAreReadWithoutGaps(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, hub *account) {
		from, until := period.from.UnixMilli(), period.until.UnixMilli()
		// One change before the period, 60 apart, 130 at one moment, 30 apart and one at its end.
		moments := []int64{from - 1}
		for i := range int64(60) {
			moments = append(moments, from+i)
		}
		moments = append(moments, slices.Repeat([]int64{from + 100}, 130)...)
		for i := range int64(30) {
			moments = append(moments, from+200+i)
		}
		moments = append(moments, until)
		want := map[string]bool{}
		for id := 1; id <= 220; id++ {
			want[strconv.Itoa(id)] = true
		}
		hub.routes = changes(moments)
		// A contact already read changes again after each page and leaves the period. The others move up
		// in the order, and none of them may be skipped.
		again := 1
		seen := map[string]bool{}
		var checkpoint []byte
		for range 30 {
			page := read(t, executor, func(req *v1.ReadImportPageRequest) {
				ofPeriod(req)
				req.Checkpoint = checkpoint
			})
			require.Nil(t, page.GetIssue())
			for _, operation := range page.GetOperations() {
				seen[operation.GetCustomer().GetExternalId()] = true
			}
			if page.GetComplete() {
				assert.Equal(t, want, seen)
				jsontest.Same(t, []byte(hub.bodies[0]), search("lastmodifieddate"))
				return
			}
			require.NotEqual(t, string(checkpoint), string(page.GetCheckpoint()), "the read does not move on")
			checkpoint = page.GetCheckpoint()
			moments[again] = until + int64(again)
			again++
		}
		require.FailNow(t, "the read does not end")
	})
}

func TestAPageThatCannotBeGoneOnFromFails(t *testing.T) {
	found := func(row object, after string) string {
		return jsontest.Of(object{"results": list{row}, "paging": object{"next": object{"after": after}}})
	}
	for name, test := range map[string]struct {
		call, body string
		checkpoint string
	}{
		"the list gives the same page":   {listContacts, found(object{"id": "501"}, "500"), "500"},
		"the search gives the same page": {searchContacts, found(changedAt(1, period.from), "25"), jsontest.Of(object{"from": period.from.UnixMilli(), "after": "25"})},
		"an empty page names itself":     {searchContacts, `{"results":[],"paging":{"next":{"after":"25"}}}`, jsontest.Of(object{"from": period.from.UnixMilli(), "after": "25"})},
		"changed before the period":      {searchContacts, found(changedAt(1, period.from.Add(-time.Second)), "25"), ""},
		"changed at its end":             {searchContacts, found(changedAt(1, period.until), "25"), ""},
		"changed at no moment":           {searchContacts, found(object{"id": "1"}, "25"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{test.call: says(200, test.body)}, func(t *testing.T, executor integrations.Executor, hub *account) {
				req := contactsRequest()
				req.Checkpoint = []byte(test.checkpoint)
				if test.call == searchContacts {
					ofPeriod(req)
				}
				_, err := executor.ReadImportPage(t.Context(), req)
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{test.call}, hub.calls)
			})
		})
	}
}

// A page that names the next one is not the last, whatever it holds.
func TestAnEmptyPageOfTheSearchDoesNotEndTheRead(t *testing.T) {
	answers := oneContact(object{})
	answers[searchContacts] = func(_ url.Values, body string) reply {
		var asked struct{ After string }
		_ = json.Unmarshal([]byte(body), &asked)
		if asked.After == "" {
			return reply{body: `{"results":[],"paging":{"next":{"after":"25"}}}`}
		}
		return reply{body: jsontest.Of(object{"results": list{changedAt(501, period.from)}})}
	}
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		page := read(t, executor, ofPeriod)
		require.Nil(t, page.GetIssue())
		assert.Empty(t, page.GetOperations())
		require.False(t, page.GetComplete())
		page = read(t, executor, func(req *v1.ReadImportPageRequest) {
			ofPeriod(req)
			req.Checkpoint = page.GetCheckpoint()
		})
		assert.Len(t, page.GetOperations(), 1)
		assert.True(t, page.GetComplete())
		jsontest.Same(t, []byte(hub.bodies[1]), jsontest.Edit(t, search("lastmodifieddate"), jsontest.Add("/after", "25")))
	})
}

func TestAContactWithoutAnIDFailsTheRead(t *testing.T) {
	each(t, with(oneContact(object{}), listContacts, 200, `{"results":[{}]}`), func(t *testing.T, executor integrations.Executor, hub *account) {
		_, err := executor.ReadImportPage(t.Context(), contactsRequest())
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{listContacts, getProperties}, hub.calls)
	})
}

func TestAReadOfChangesThatCannotBeAskedFor(t *testing.T) {
	const moment, later = "2026-12-01T00:00:00Z", "2026-12-01T01:00:00Z"
	for name, test := range map[string]struct {
		window     *v1.ImportReadWindow
		checkpoint string
	}{
		"no start":             {&v1.ImportReadWindow{UpdatedUntil: later}, ""},
		"no end":               {&v1.ImportReadWindow{UpdatedFrom: moment}, ""},
		"an empty period":      {&v1.ImportReadWindow{UpdatedFrom: moment, UpdatedUntil: moment}, ""},
		"another's checkpoint": {&v1.ImportReadWindow{UpdatedFrom: moment, UpdatedUntil: later}, "after"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, hub *account) {
				page := read(t, executor, func(req *v1.ReadImportPageRequest) {
					req.Window, req.Checkpoint = test.window, []byte(test.checkpoint)
				})
				assertRefused(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, page)
				assert.Empty(t, hub.calls)
			})
		})
	}
}

func TestAnAccountWithoutAKeyIsNotCalled(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, hub *account) {
		report := check(t, executor, nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.Account.Access = integrations.ByCredentials(nil) })
		assertRefused(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, page)
		assert.Empty(t, hub.calls)
	})
}

// emptyAccount answers a check, and holds neither contacts nor deals.
func emptyAccount() routes {
	return routes{
		getDetails: says(200, `{"portalId":42}`), listContacts: says(200, `{"results":[]}`),
		listDeals: says(200, `{"results":[]}`), getPipelines: says(200, `{"results":[]}`),
	}
}

func TestCheckConnection(t *testing.T) {
	const (
		available   = v1.CheckState_CHECK_STATE_AVAILABLE
		unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
		unknown     = v1.CheckState_CHECK_STATE_UNKNOWN
		denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
		down        = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	)
	// stream is what the check says of a stream.
	stream := func(id string, state v1.CheckState, issue v1.IssueKind) *v1.ResourceAccess {
		access := &v1.ResourceAccess{Id: id, Availability: state}
		if issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			access.Issue = &v1.Issue{Kind: issue}
		}
		return access
	}
	refused := func(state v1.CheckState, issue v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: state, Issue: &v1.Issue{Kind: issue}}
	}
	connected := func(streams ...*v1.ResourceAccess) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: available, AccountId: "42", ImportStreams: streams}
	}
	for name, test := range map[string]struct {
		call  string
		reply reply
		want  *v1.CheckConnectionResponse
		calls []string
	}{
		"available": {getDetails, reply{200, `{"portalId":42}`},
			connected(stream("contacts", available, 0), stream("deals", available, 0)), []string{getDetails, listContacts, listDeals, getPipelines}},
		// A deal is about its contact.
		"no access to contacts": {listContacts, reply{403, `{"category":"MISSING_SCOPES"}`},
			connected(stream("contacts", unavailable, denied), stream("deals", unavailable, denied)), []string{getDetails, listContacts}},
		// A key without the scope of deals still checks out, with the stream unavailable.
		"no access to deals": {listDeals, reply{403, `{"category":"MISSING_SCOPES"}`},
			connected(stream("contacts", available, 0), stream("deals", unavailable, denied)), []string{getDetails, listContacts, listDeals}},
		"no access to pipelines": {getPipelines, reply{403, `{"category":"MISSING_SCOPES"}`},
			connected(stream("contacts", available, 0), stream("deals", unavailable, denied)), []string{getDetails, listContacts, listDeals, getPipelines}},
		"contacts are down": {listContacts, reply{502, ``},
			connected(stream("contacts", unknown, down), stream("deals", unknown, down)), []string{getDetails, listContacts}},
		"revoked key":                 {getDetails, reply{401, `{}`}, refused(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), []string{getDetails}},
		"HubSpot is down":             {getDetails, reply{502, `{}`}, refused(unknown, down), []string{getDetails}},
		"an account without a Hub ID": {getDetails, reply{200, `{}`}, refused(unknown, down), []string{getDetails}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(emptyAccount(), test.call, test.reply.status, test.reply.body), func(t *testing.T, executor integrations.Executor, hub *account) {
				report := check(t, executor, map[string]string{"serviceKey": "example-key"})
				assert.Empty(t, cmp.Diff(test.want, report, protocmp.Transform()))
				assert.Equal(t, test.calls, hub.calls)
			})
		})
	}
}

func TestAHubIDThatIsNoneFailsTheCheck(t *testing.T) {
	each(t, with(emptyAccount(), getDetails, 200, `{"portalId":-42}`), func(t *testing.T, executor integrations.Executor, hub *account) {
		_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: contactsRequest().GetAccount()})
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{getDetails}, hub.calls)
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	hub := &account{routes: emptyAccount(), key: "example-service-key"}
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(hubspot.New(&http.Client{Transport: hub})))
	integrationstest.SettingsVersions(t, registry, hubspot.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: hubspot.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "42", report.GetAccountId())
		})
}

func TestAPageWithoutItsList(t *testing.T) {
	for name, body := range map[string]string{"missing": `{}`, "null": `{"results":null}`} {
		t.Run(name, func(t *testing.T) {
			for _, call := range []string{listContacts, getProperties, readContacts, getTypes} {
				t.Run(call, func(t *testing.T) {
					each(t, with(oneContact(object{"email": "ada@example.com"}), call, 200, body), func(t *testing.T, executor integrations.Executor, hub *account) {
						page := read(t, executor, func(req *v1.ReadImportPageRequest) {
							req.Parameters = map[string]string{"subscriptionType": "Newsletter"}
						})
						assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, page)
						assert.Equal(t, call, hub.calls[len(hub.calls)-1])
					})
				})
			}
			t.Run(searchContacts, func(t *testing.T) {
				each(t, routes{searchContacts: says(200, body)}, func(t *testing.T, executor integrations.Executor, _ *account) {
					assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, read(t, executor, ofPeriod))
				})
			})
		})
	}
	t.Run("empty", func(t *testing.T) {
		answers := routes{listContacts: says(200, `{"results":[]}`), searchContacts: says(200, `{"results":[]}`)}
		each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
			for call, change := range map[string]func(*v1.ReadImportPageRequest){listContacts: nil, searchContacts: ofPeriod} {
				page := read(t, executor, change)
				assert.Nil(t, page.GetIssue(), call)
				assert.True(t, page.GetComplete(), call)
				assert.Empty(t, page.GetOperations(), call)
			}
		})
	})
}
