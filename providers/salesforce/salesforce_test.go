package salesforce_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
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
	"github.com/getsphericon/integrations/providers/salesforce"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

const organizationID = "00Dxx0000001gPLEAY"

// The calls of the adapter.
const (
	getToken        = "POST /services/oauth2/token"
	runQuery        = "GET /services/data/v66.0/query"
	describeContact = "GET /services/data/v66.0/sobjects/Contact/describe"
	describeLead    = "GET /services/data/v66.0/sobjects/Lead/describe"
	readContacts    = "POST /services/data/v66.0/composite/sobjects/Contact"
	readLeads       = "POST /services/data/v66.0/composite/sobjects/Lead"
)

var tokenAnswer = jsontest.Of(object{
	"access_token": "example-token", "id": "https://login.salesforce.com/id/" + organizationID + "/005xx000001SwiUAAS", "token_type": "Bearer",
})

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// reply is an answer of Salesforce, of the status 200 when it names none.
type reply struct {
	status int
	body   string
}

// route answers by the SOQL statement or the body of a request.
type route = func(statement, body string) reply

// routes answer "METHOD /path".
type routes map[string]route

func says(status int, body string) route {
	return func(string, string) reply { return reply{status, body} }
}

// refuses is a refusal of the data API.
func refuses(status int, code string) route {
	return says(status, jsontest.Of(list{object{"errorCode": code}}))
}

// with is the routes with one of them answering otherwise.
func with(answers routes, call string, answer route) routes {
	changed := maps.Clone(answers)
	changed[call] = answer
	return changed
}

// organization keeps what it was asked: a call, its statement and its body have the same index. It gives its token to
// the app alone, and answers anything else for the token alone.
type organization struct {
	routes     routes
	calls      []string
	statements []string
	bodies     []string
}

func (o *organization) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.Path, ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	authorized := req.Header.Get("Authorization") == "Bearer example-token"
	if call == getToken {
		form := url.Values{"grant_type": {"client_credentials"}, "client_id": {"example-key"}, "client_secret": {"example-secret"}}
		authorized = body == form.Encode()
	}
	expected := req.URL.Scheme == "https" && req.URL.Host == "example.my.salesforce.com" && authorized
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	statement := req.URL.Query().Get("q")
	o.calls = append(o.calls, call)
	o.statements = append(o.statements, statement)
	o.bodies = append(o.bodies, body)
	r := reply{status: http.StatusTeapot}
	if expected {
		r = reply{http.StatusNotFound, `[{"errorCode":"NOT_FOUND"}]`}
		if answer := o.routes[call]; answer != nil {
			r = answer(statement, body)
		} else if call == getToken {
			r = reply{body: tokenAnswer}
		}
	}
	return &http.Response{
		StatusCode: cmp.Or(r.status, http.StatusOK), Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an organization of its own.
func each(t *testing.T, answers routes, run func(t *testing.T, executor integrations.Executor, org *organization)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			org := &organization{routes: answers}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(salesforce.New(&http.Client{Transport: org})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, org)
		})
	}
}

var app = map[string]string{"domain": "example.my.salesforce.com", "consumerKey": "example-key", "consumerSecret": "example-secret"}

// request asks for the first page of a stream.
func request(stream string) *v1.ReadImportPageRequest {
	mode := "all"
	if stream == "opportunities" {
		mode = "backfill"
	}
	return &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Id: organizationID, Access: integrations.ByCredentials(app)},
		StreamId: stream, SyncMode: mode,
	}
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), req)
	require.NoError(t, err)
	return page
}

// assertFails holds a read to an error.
func assertFails(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) {
	t.Helper()
	_, err := executor.ReadImportPage(t.Context(), req)
	// The executor keeps the adapter's own error to itself.
	assert.ErrorContains(t, err, "failed")
}

// assertRefused holds a page to an issue and nothing else.
func assertRefused(t *testing.T, want v1.IssueKind, page *v1.ReadImportPageResponse) {
	t.Helper()
	assert.Equal(t, want, page.GetIssue().GetKind())
	assert.False(t, page.GetComplete())
	assert.Empty(t, page.GetOperations())
}

// oneCustomer is the only person of a page that is the last one.
func oneCustomer(t *testing.T, page *v1.ReadImportPageResponse) *v1.Customer {
	t.Helper()
	require.Nil(t, page.GetIssue())
	assert.True(t, page.GetComplete())
	require.Len(t, page.GetOperations(), 1)
	customer := page.GetOperations()[0].GetCustomer()
	require.NotNil(t, customer)
	return customer
}

func id(n int) string { return fmt.Sprintf("003%015d", n) }

// stamp is how Salesforce writes a moment.
func stamp(t time.Time) string { return t.Format("2006-01-02T15:04:05.000-0700") }

// found is the answer of a query.
func found(records ...any) string { return jsontest.Of(object{"records": append(list{}, records...)}) }

// described is the description of an object with the fields of a person and more.
func described(more ...any) route {
	fields := list{
		object{"name": "Id", "type": "id"}, object{"name": "Email", "type": "email"}, object{"name": "Phone", "type": "phone"},
		object{"name": "MobilePhone", "type": "phone"}, object{"name": "FirstName", "type": "string"}, object{"name": "LastName", "type": "string"},
		object{"name": "HasOptedOutOfEmail", "type": "boolean"},
	}
	return says(200, jsontest.Of(object{"fields": append(fields, more...)}))
}

// oneContact is an organization with one contact, who has an address unless the values have another, and with more
// fields than those of a person.
func oneContact(values object, more ...any) routes {
	contact := object{"Id": id(1), "Email": "ada@example.com"}
	maps.Copy(contact, values)
	return routes{
		runQuery:        says(200, found(object{"Id": id(1), "SystemModstamp": "2026-12-01T10:00:00.000+0000"})),
		describeContact: described(more...),
		readContacts:    says(200, jsontest.Of(list{contact})),
	}
}

func TestAContactIsReadWithTheFieldsTheUserMaySee(t *testing.T) {
	custom := func(name, kind string, length int) object {
		return object{"name": name, "type": kind, "length": length, "custom": true}
	}
	answers := oneContact(
		object{
			"Phone": "(202) 555-0144", "MobilePhone": "+44 20 7946 0958", "FirstName": "Ada", "LastName": "Lovelace", "HasOptedOutOfEmail": false,
			"Title": "Countess", "Score__c": 7.5, "Vip__c": true, "Empty__c": "", "Notes__c": strings.Repeat("a", 513),
		},
		object{"name": "Title", "type": "string"}, object{"name": "Birthdate", "type": "date"}, custom("Score__c", "double", 0), custom("Vip__c", "boolean", 0),
		custom("Empty__c", "string", 255), custom("Address__c", "address", 0), custom("Notes__c", "textarea", 512), custom("History__c", "textarea", 513),
		custom("A_name_of_more_than_forty_characters_is_none__c", "string", 255),
	)
	want := &v1.Customer{
		ExternalId: id(1), Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace",
		Properties: map[string]*structpb.Value{
			"custom.Title": structpb.NewStringValue("Countess"), "custom.Score__c": structpb.NewNumberValue(7.5), "custom.Vip__c": structpb.NewBoolValue(true),
		},
	}
	each(t, answers, func(t *testing.T, executor integrations.Executor, org *organization) {
		assert.Empty(t, gocmp.Diff(want, oneCustomer(t, read(t, executor, request("contacts"))), protocmp.Transform()))
		require.Equal(t, []string{getToken, runQuery, describeContact, readContacts}, org.calls)
		jsontest.Same(t, []byte(org.bodies[3]), jsontest.Of(object{"ids": list{id(1)}, "fields": list{
			"Id", "Email", "Phone", "MobilePhone", "FirstName", "LastName", "HasOptedOutOfEmail", "Title", "Score__c", "Vip__c", "Empty__c", "Notes__c",
		}}))
	})
}

func TestEmailSubscription(t *testing.T) {
	subscribed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
	unsubscribed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	box := func(name string, more object) object {
		field := object{"name": name, "type": "boolean", "custom": true}
		maps.Copy(field, more)
		return field
	}
	fields := list{
		box("Agreed__c", nil), box("Agreed_On__c", object{"type": "date"}), box("DoNotCall", object{"custom": false}),
		box("Mailable__c", object{"calculated": true}), box("Asked__c", object{"defaultValue": true}), box("Asked_Too__c", object{"defaultValue": "true"}),
	}
	answered := func(refused, agreed bool) object { return object{"HasOptedOutOfEmail": refused, "Agreed__c": agreed} }
	for name, test := range map[string]struct {
		consentField string
		values       object
		want         *v1.EmailSubscription
	}{
		"never asked":               {"", answered(false, true), nil},
		"agreed":                    {"Agreed__c", answered(false, true), subscribed},
		"an unchecked box":          {"Agreed__c", answered(false, false), nil},
		"opted out":                 {"", answered(true, false), unsubscribed},
		"opted out after an answer": {"Agreed__c", answered(true, true), unsubscribed},
		"opted out at no address":   {"Agreed__c", object{"HasOptedOutOfEmail": true, "Email": nil}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneContact(test.values, fields...), func(t *testing.T, executor integrations.Executor, _ *organization) {
				req := request("contacts")
				req.Parameters = map[string]string{"consentField": test.consentField}
				assert.Empty(t, gocmp.Diff(test.want, oneCustomer(t, read(t, executor, req)).GetEmailSubscription(), protocmp.Transform()))
			})
		})
	}
	for name, field := range map[string]string{
		"a field that does not exist":        "Missing__c",
		"a box of Salesforce's own":          "DoNotCall",
		"a formula":                          "Mailable__c",
		"a box checked by default":           "Asked__c",
		"a box checked by default, in words": "Asked_Too__c",
		"a field that is no checkbox":        "Agreed_On__c",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneContact(object{field: true}, fields...), func(t *testing.T, executor integrations.Executor, org *organization) {
				req := request("contacts")
				req.Parameters = map[string]string{"consentField": field}
				assertRefused(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, read(t, executor, req))
				assert.Equal(t, []string{getToken, runQuery, describeContact}, org.calls)
			})
		})
	}
}

// An opt-out the user may not see stops the import: the person would come as one who never refused.
func TestAHiddenOptOutStopsTheImport(t *testing.T) {
	answers := with(oneContact(nil), describeContact, says(200, `{"fields":[{"name":"Id","type":"id"},{"name":"Email","type":"email"}]}`))
	each(t, answers, func(t *testing.T, executor integrations.Executor, org *organization) {
		assertRefused(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, read(t, executor, request("contacts")))
		assert.Equal(t, []string{getToken, runQuery, describeContact}, org.calls)
	})
}

var (
	idAfter = regexp.MustCompile(`Id > '([a-zA-Z0-9]+)'`)
	moment  = regexp.MustCompile(`SystemModstamp (>=|<|>) (\S+?)(\)| |$)`)
	limited = regexp.MustCompile(` ORDER BY (Id|SystemModstamp, Id) LIMIT ([0-9]+)$`)
)

// bounds are the moments a statement compares the last change with, by their operators.
func bounds(statement string) (map[string]time.Time, error) {
	found := map[string]time.Time{}
	for _, match := range moment.FindAllStringSubmatch(statement, -1) {
		at, err := time.Parse(time.RFC3339, match[2])
		if err != nil {
			return nil, err
		}
		found[match[1]] = at
	}
	return found, nil
}

// changed answers a query of records that last changed at the given moments, by its conditions, its order and its
// limit. A record has an id of its index and the values.
func changed(moments []time.Time, id func(int) string, values object) route {
	malformed := refuses(400, "MALFORMED_QUERY")
	return func(statement, _ string) reply {
		after := ""
		if match := idAfter.FindStringSubmatch(statement); match != nil {
			after = match[1]
		}
		bounds, err := bounds(statement)
		page := limited.FindStringSubmatch(statement)
		if err != nil || page == nil {
			return malformed("", "")
		}
		type row struct {
			id string
			at time.Time
		}
		var rows []row
		for n, at := range moments {
			row := row{id(n), at}
			switch until, windowed := bounds["<"]; {
			case !windowed:
				if row.id <= after {
					continue
				}
			case !at.Before(until):
				continue
			case at.Before(bounds[">="]):
				continue
			case after != "" && !at.After(bounds[">"]) && row.id <= after:
				continue
			}
			rows = append(rows, row)
		}
		if page[1] != "Id" {
			slices.SortStableFunc(rows, func(a, b row) int { return a.at.Compare(b.at) })
		}
		limit, err := strconv.Atoi(page[2])
		if err != nil {
			return malformed("", "")
		}
		records := list{}
		for _, row := range rows[:min(len(rows), limit)] {
			record := object{"Id": row.id, "SystemModstamp": stamp(row.at)}
			maps.Copy(record, values)
			records = append(records, record)
		}
		return reply{body: found(records...)}
	}
}

// people is an organization whose contacts last changed at the given moments and have the values.
func people(moments []time.Time, values object) routes {
	return routes{
		runQuery: changed(moments, id, nil), describeContact: described(),
		readContacts: func(_, body string) reply {
			var asked struct{ IDs []string }
			_ = json.Unmarshal([]byte(body), &asked)
			records := list{}
			for _, id := range asked.IDs {
				record := object{"Id": id}
				maps.Copy(record, values)
				records = append(records, record)
			}
			return reply{body: jsontest.Of(records)}
		},
	}
}

// ids are those of a number of records from the first on.
func ids(first, count int) map[string]bool {
	out := map[string]bool{}
	for n := range count {
		out[id(first+n)] = true
	}
	return out
}

// readAll is the ids of the contacts on every page, and how many each page had.
func readAll(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, between func(page int)) (seen map[string]bool, sizes []int) {
	t.Helper()
	seen = map[string]bool{}
	req := request("contacts")
	req.Window = window
	for number := range 20 {
		page := read(t, executor, req)
		require.Nil(t, page.GetIssue())
		sizes = append(sizes, len(page.GetOperations()))
		for _, operation := range page.GetOperations() {
			seen[operation.GetCustomer().GetExternalId()] = true
		}
		if page.GetComplete() {
			return seen, sizes
		}
		req.Checkpoint = page.GetCheckpoint()
		if between != nil {
			between(number)
		}
	}
	require.FailNow(t, "the read does not end")
	return nil, nil
}

func TestEveryRecordIsRead(t *testing.T) {
	each(t, people(make([]time.Time, 250), nil), func(t *testing.T, executor integrations.Executor, _ *organization) {
		seen, sizes := readAll(t, executor, nil, nil)
		assert.Equal(t, ids(0, 250), seen)
		assert.Equal(t, []int{100, 100, 50}, sizes)
	})
}

// period is the window of a read of what changed between two moments.
func period(from, until time.Time) *v1.ImportReadWindow {
	return &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339Nano), UpdatedUntil: until.Format(time.RFC3339Nano)}
}

// 230 contacts changed in the period, 150 of them at one moment. Contacts already read change again
// between the pages and leave it, which must hide none of the others.
func TestChangesAreReadWithoutGaps(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := from.Add(time.Hour)
	each(t, nil, func(t *testing.T, executor integrations.Executor, org *organization) {
		moments := []time.Time{from.Add(-time.Hour), until}
		moments = append(moments, lo.Times(230, func(n int) time.Time { return from.Add(time.Duration(max(0, n-150)) * time.Second) })...)
		org.routes = people(moments, nil)
		seen, _ := readAll(t, executor, period(from, until), func(page int) { moments[2+page] = until.Add(time.Minute) })
		assert.Equal(t, ids(2, 230), seen)
	})
}

// A change is stamped before it is committed, so one just before the period may never have been read.
func TestAReadOfChangesStartsBeforeItsPeriod(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		before time.Duration
		want   map[string]bool
	}{
		"ten minutes":           {10 * time.Minute, ids(0, 1)},
		"more than ten minutes": {10*time.Minute + time.Millisecond, ids(0, 0)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, people([]time.Time{from.Add(-test.before)}, nil), func(t *testing.T, executor integrations.Executor, _ *organization) {
				seen, _ := readAll(t, executor, period(from, from.Add(time.Hour)), nil)
				assert.Equal(t, test.want, seen)
			})
		})
	}
}

func TestTheQueryOfAPage(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00.0001Z"}
	after := jsontest.Of(object{"at": "2026-12-01T10:30:00.000Z", "id": id(7)})
	for name, test := range map[string]struct {
		stream, checkpoint string
		window             *v1.ImportReadWindow
		want               string
	}{
		"the first": {"contacts", "", nil, "SELECT Id, SystemModstamp FROM Contact ORDER BY Id LIMIT 100"},
		"a later one": {"leads", jsontest.Of(object{"id": id(7)}), nil,
			"SELECT Id, SystemModstamp FROM Lead WHERE IsConverted = false AND Id > '" + id(7) + "' ORDER BY Id LIMIT 100"},
		// Salesforce compares whole milliseconds, so the end of the period is the next one.
		"the first of changes": {"contacts", "", window,
			"SELECT Id, SystemModstamp FROM Contact WHERE SystemModstamp < 2026-12-01T11:00:00.001Z AND SystemModstamp >= 2026-12-01T09:50:00.000Z" +
				" ORDER BY SystemModstamp, Id LIMIT 100"},
		"the first of changed leads": {"leads", "", window,
			"SELECT Id, SystemModstamp FROM Lead WHERE IsConverted = false AND SystemModstamp < 2026-12-01T11:00:00.001Z" +
				" AND SystemModstamp >= 2026-12-01T09:50:00.000Z ORDER BY SystemModstamp, Id LIMIT 100"},
		"a later one of changes": {"leads", after, window,
			"SELECT Id, SystemModstamp FROM Lead WHERE IsConverted = false AND SystemModstamp < 2026-12-01T11:00:00.001Z" +
				" AND SystemModstamp >= 2026-12-01T10:30:00.000Z AND (SystemModstamp > 2026-12-01T10:30:00.000Z OR Id > '" + id(7) + "')" +
				" ORDER BY SystemModstamp, Id LIMIT 100"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, routes{runQuery: says(200, found())}, func(t *testing.T, executor integrations.Executor, org *organization) {
				req := request(test.stream)
				req.Checkpoint, req.Window = []byte(test.checkpoint), test.window
				page := read(t, executor, req)
				assert.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				require.Equal(t, []string{getToken, runQuery}, org.calls)
				assert.Equal(t, test.want, org.statements[1])
			})
		})
	}
}

func TestAReadThatCannotBeAskedFor(t *testing.T) {
	const from, until = "2026-12-01T10:00:00Z", "2026-12-01T11:00:00Z"
	hour := &v1.ImportReadWindow{UpdatedFrom: from, UpdatedUntil: until}
	for name, test := range map[string]struct {
		checkpoint string
		window     *v1.ImportReadWindow
	}{
		"another's checkpoint":                          {"after", nil},
		"a checkpoint of no record":                     {`{}`, nil},
		"a checkpoint that changes the query":           {`{"id":"' OR Id != '"}`, nil},
		"a checkpoint of another shape":                 {jsontest.Of(object{"id": id(1), "told": "one"}), nil},
		"a checkpoint that changes the query of a part": {jsontest.Of(object{"id": "' OR Id != '", "partial": id(1)}), nil},
		"a checkpoint of a negative count":              {jsontest.Of(object{"id": id(1), "told": -1}), nil},
		"a checkpoint of changes at no moment":          {jsontest.Of(object{"id": id(1)}), hour},
		"a period without a start":                      {"", &v1.ImportReadWindow{UpdatedUntil: until}},
		"a period without an end":                       {"", &v1.ImportReadWindow{UpdatedFrom: from}},
		"an empty period":                               {"", &v1.ImportReadWindow{UpdatedFrom: from, UpdatedUntil: from}},
	} {
		for _, stream := range []string{"contacts", "opportunities"} {
			t.Run(name+" of "+stream, func(t *testing.T) {
				each(t, crm("USD"), func(t *testing.T, executor integrations.Executor, org *organization) {
					req := request(stream)
					req.Checkpoint, req.Window = []byte(test.checkpoint), test.window
					assertRefused(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, read(t, executor, req))
					assert.NotContains(t, org.calls, runQuery)
				})
			})
		}
	}
}

// 100 people with 60 full fields make more than one answer of the executor may carry.
func TestAPageOfFullRecordsIsSplit(t *testing.T) {
	var fields list
	values := object{}
	for n := range 60 {
		name := fmt.Sprintf("Text_%d__c", n)
		fields = append(fields, object{"name": name, "type": "string", "custom": true})
		values[name] = strings.Repeat("a", 512)
	}
	answers := with(people(make([]time.Time, 150), values), describeContact, described(fields...))
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *organization) {
		seen, sizes := readAll(t, executor, nil, nil)
		assert.Equal(t, ids(0, 150), seen)
		assert.Less(t, sizes[0], 100)
	})
}

func TestLeadsAreReadUntilTheyConvert(t *testing.T) {
	each(t, routes{
		runQuery: says(200, found(
			object{"Id": id(1), "SystemModstamp": "2026-12-01T10:00:00.000+0000"}, object{"Id": id(2), "SystemModstamp": "2026-12-01T10:00:00.000+0000"},
		)),
		describeLead: described(object{"name": "Status", "type": "picklist"}),
		// A record deleted since the query is null.
		readLeads: says(200, jsontest.Of(list{object{"Id": id(1), "Status": "Working"}, nil})),
	}, func(t *testing.T, executor integrations.Executor, org *organization) {
		want := &v1.Customer{ExternalId: id(1), Properties: map[string]*structpb.Value{"custom.Status": structpb.NewStringValue("Working")}}
		assert.Empty(t, gocmp.Diff(want, oneCustomer(t, read(t, executor, request("leads"))), protocmp.Transform()))
		require.Equal(t, []string{getToken, runQuery, describeLead, readLeads}, org.calls)
		assert.Equal(t, "SELECT Id, SystemModstamp FROM Lead WHERE IsConverted = false ORDER BY Id LIMIT 100", org.statements[1])
	})
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

// resource is what a check says of a stream.
func resource(stream string, state v1.CheckState, issue v1.IssueKind) *v1.ResourceAccess {
	access := &v1.ResourceAccess{Id: stream, Availability: state}
	if issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
		access.Issue = &v1.Issue{Kind: issue}
	}
	return access
}

// connection is a check of the organization whose people and opportunities stand as they are given.
func connection(peopleState v1.CheckState, peopleIssue v1.IssueKind, dealsState v1.CheckState, dealsIssue v1.IssueKind) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: organizationID,
		ImportStreams: []*v1.ResourceAccess{
			resource("contacts", peopleState, peopleIssue), resource("leads", peopleState, peopleIssue), resource("opportunities", dealsState, dealsIssue),
		},
		Permissions: []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_WON_DEALS_READ, Availability: dealsState}},
	}
}

const (
	available   = v1.CheckState_CHECK_STATE_AVAILABLE
	unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
	unknown     = v1.CheckState_CHECK_STATE_UNKNOWN

	setup       = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
	temporarily = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	credentials = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
)

func TestWhatTheTokenEndpointSays(t *testing.T) {
	for name, test := range map[string]struct {
		answer route
		state  v1.CheckState
		issue  v1.IssueKind
	}{
		"a wrong secret":    {says(400, `{"error":"invalid_client"}`), unavailable, credentials},
		"a wrong key":       {says(400, `{"error":"invalid_client_id"}`), unavailable, credentials},
		"no user to run as": {says(400, `{"error":"invalid_grant"}`), unavailable, setup},
		"too many logins":   {says(400, `{"error":"invalid_grant","error_description":"login rate exceeded"}`), unknown, throttled},
		"a moved domain":    {says(302, ``), unavailable, setup},
		"an outage":         {says(503, ``), unknown, temporarily},
		"no token":          {says(200, `{"id":"https://login.salesforce.com/id/00Dxx0000001gPLEAY/005xx000001SwiUAAS"}`), unknown, temporarily},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(crm("USD"), getToken, test.answer), func(t *testing.T, executor integrations.Executor, org *organization) {
				want := &v1.CheckConnectionResponse{Access: test.state, Issue: &v1.Issue{Kind: test.issue}}
				assert.Empty(t, gocmp.Diff(want, check(t, executor, app), protocmp.Transform()))
				assertRefused(t, test.issue, read(t, executor, request("contacts")))
				assert.Equal(t, []string{getToken, getToken}, org.calls)
			})
		})
	}
}

func TestATokenOfNoOrganizationFails(t *testing.T) {
	answers := with(crm("USD"), getToken, says(200, `{"access_token":"example-token","id":"https://login.salesforce.com/id/"}`))
	each(t, answers, func(t *testing.T, executor integrations.Executor, org *organization) {
		assertFails(t, executor, request("contacts"))
		assert.Equal(t, []string{getToken}, org.calls)
	})
}

func TestTheDomainOfAnAccount(t *testing.T) {
	typed := func(setting, value string) map[string]string {
		settings := maps.Clone(app)
		settings[setting] = value
		return settings
	}
	t.Run("another spelling", func(t *testing.T) {
		each(t, crm("USD"), func(t *testing.T, executor integrations.Executor, _ *organization) {
			report := check(t, executor, typed("domain", " Example.My.Salesforce.com "))
			assert.Empty(t, gocmp.Diff(connection(available, 0, available, 0), report, protocmp.Transform()))
		})
	})
	// The secret goes to the domain, so no other host is taken.
	for name, settings := range map[string]map[string]string{
		"another host":         typed("domain", "example.com"),
		"a host made to match": typed("domain", "example.com/.my.salesforce.com"),
		"a host before it":     typed("domain", "example.my.salesforce.com.example.com"),
		"no key":               typed("consumerKey", ""),
		"no secret":            typed("consumerSecret", ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, crm("USD"), func(t *testing.T, executor integrations.Executor, org *organization) {
				want := &v1.CheckConnectionResponse{Access: unavailable, Issue: &v1.Issue{Kind: credentials}}
				assert.Empty(t, gocmp.Diff(want, check(t, executor, settings), protocmp.Transform()))
				assert.Empty(t, org.calls)
			})
		})
	}
}

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		query route
		state v1.CheckState
		issue v1.IssueKind
	}{
		"available":                 {says(200, `{"records":[]}`), available, 0},
		"a hidden opt-out":          {refuses(400, "INVALID_FIELD"), unavailable, setup},
		"no access to objects":      {refuses(400, "INVALID_TYPE"), unavailable, denied},
		"no access to the records":  {refuses(400, "INSUFFICIENT_ACCESS"), unavailable, denied},
		"a slow query":              {refuses(400, "QUERY_TIMEOUT"), unknown, temporarily},
		"out of requests":           {refuses(403, "REQUEST_LIMIT_EXCEEDED"), unknown, throttled},
		"an answer without records": {says(200, `{}`), unknown, temporarily},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(crm("USD"), runQuery, test.query), func(t *testing.T, executor integrations.Executor, org *organization) {
				want := connection(test.state, test.issue, test.state, test.issue)
				assert.Empty(t, gocmp.Diff(want, check(t, executor, app), protocmp.Transform()))
				require.Subset(t, org.statements, []string{
					"SELECT Id, SystemModstamp, HasOptedOutOfEmail FROM Contact LIMIT 1", "SELECT Id, SystemModstamp, HasOptedOutOfEmail FROM Lead LIMIT 1",
				})
			})
		})
	}
}

// An app of another organization must not fill the one the records are kept under.
func TestAnotherOrganizationIsRefused(t *testing.T) {
	for _, stream := range []string{"contacts", "opportunities"} {
		t.Run(stream, func(t *testing.T) {
			each(t, oneContact(nil), func(t *testing.T, executor integrations.Executor, org *organization) {
				req := request(stream)
				req.Account.Id = "00Dxx0000009zzzEAA"
				assertRefused(t, credentials, read(t, executor, req))
				assert.Equal(t, []string{getToken}, org.calls)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(salesforce.New(&http.Client{Transport: &organization{routes: crm("USD")}})))
	integrationstest.SettingsVersions(t, registry, salesforce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Empty(t, gocmp.Diff(connection(available, 0, available, 0), report, protocmp.Transform()))
		})
}

func TestAPageWithoutItsRecordsIsNotTheEnd(t *testing.T) {
	t.Run("an empty one is", func(t *testing.T) {
		each(t, routes{runQuery: says(200, `{"totalSize":0,"done":true,"records":[]}`)}, func(t *testing.T, executor integrations.Executor, _ *organization) {
			page := read(t, executor, request("contacts"))
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
			assert.Empty(t, page.GetOperations())
		})
	})
	for name, test := range map[string]struct{ call, body string }{
		"no records":      {runQuery, `{"totalSize":0,"done":true}`},
		"null records":    {runQuery, `{"totalSize":0,"done":true,"records":null}`},
		"no fields":       {describeContact, `{}`},
		"null fields":     {describeContact, `{"fields":null}`},
		"null for people": {readContacts, `null`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(oneContact(nil), test.call, says(200, test.body)), func(t *testing.T, executor integrations.Executor, org *organization) {
				assertRefused(t, temporarily, read(t, executor, request("contacts")))
				assert.Equal(t, test.call, org.calls[len(org.calls)-1])
			})
		})
	}
	for name, test := range map[string]struct{ call, body string }{
		"fewer people than were asked for": {readContacts, `[]`},
		"a record without an id":           {runQuery, `{"records":[{"SystemModstamp":"2026-12-01T10:00:00.000+0000"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(oneContact(nil), test.call, says(200, test.body)), func(t *testing.T, executor integrations.Executor, org *organization) {
				assertFails(t, executor, request("contacts"))
				assert.Equal(t, test.call, org.calls[len(org.calls)-1])
			})
		})
	}
}
