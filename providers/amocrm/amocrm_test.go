package amocrm_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/getsphericon/integrations/providers/amocrm"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	host    = "example.amocrm.ru"
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address = "https://example.com/hook"

	info = `{"id":42,"currency":"RUB"}`
)

// The requests of the adapter.
const (
	accountPath  = "GET /api/v4/account"
	contactsPath = "GET /api/v4/contacts"
	webhooksPath = "GET /api/v4/webhooks"
	createPath   = "POST /api/v4/webhooks"
	removePath   = "DELETE /api/v4/webhooks"
	leadPath     = "GET /api/v4/leads/12"
	contactPath  = "GET /api/v4/contacts/7"
	pipelinePath = "GET /api/v4/leads/pipelines/2"
)

var credentials = map[string]string{"domain": host, "accessToken": "example-access-token"}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status int
	body   string
}

func ok(body string) reply { return reply{http.StatusOK, body} }

// crm answers "METHOD /path" of one account and keeps what it was sent.
type crm struct {
	replies map[string]reply
	sent    []string
	// bodies are those of the requests that change something.
	bodies  []string
	queries map[string]url.Values
	// book, when set, answers the list of contacts, and pages do by their number.
	book  *book
	pages map[string]reply
	// hangs is the call that is never answered.
	hangs string
}

func (c *crm) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != host || req.Header.Get("Authorization") != "Bearer example-access-token" {
		c.sent = append(c.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + req.URL.Path
	c.sent = append(c.sent, call)
	if c.queries == nil {
		c.queries = map[string]url.Values{}
	}
	c.queries[call] = req.URL.Query()
	if req.Method != http.MethodGet {
		body, _ := io.ReadAll(req.Body)
		c.bodies = append(c.bodies, string(body))
	}
	if call == c.hangs {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	answer, known := c.replies[call]
	if c.book != nil && call == contactsPath {
		c.book.asked = append(c.book.asked, req.URL.Query())
		answer, known = c.book.list(req.URL.Query()), true
	}
	if c.pages != nil && call == contactsPath {
		answer, known = c.pages[req.URL.Query().Get("page")]
	}
	if !known && call == accountPath {
		answer, known = ok(info), true
	}
	if !known {
		answer = reply{http.StatusNotFound, `{}`}
	}
	return &http.Response{StatusCode: answer.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer.body)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, replies map[string]reply, run func(t *testing.T, executor integrations.Executor, c *crm)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			c := &crm{replies: replies}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(amocrm.New(&http.Client{Transport: c})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, c)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return report
}

func TestConnectionCheck(t *testing.T) {
	refused := func(access v1.CheckState, kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access, Issue: &v1.Issue{Kind: kind}}
	}
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		account reply
		want    *v1.CheckConnectionResponse
		sent    []string
	}{
		"connected": {ok(info), &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "42",
			ImportStreams: []*v1.ResourceAccess{{Id: "contacts", Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
			SubscriptionTopics: []*v1.ResourceAccess{{
				Id: "deals", Availability: unavailable, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
			}},
		}, []string{accountPath, contactsPath, webhooksPath}},
		"moved":         {reply{302, info}, refused(unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED), []string{accountPath}},
		"a wrong token": {reply{401, info}, refused(unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), []string{accountPath}},
		"unpaid":        {reply{402, info}, refused(unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED), []string{accountPath}},
		"blocked":       {reply{403, info}, refused(unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED), []string{accountPath}},
		"too fast":      {reply{429, info}, refused(unknown, v1.IssueKind_ISSUE_KIND_THROTTLED), []string{accountPath}},
		"nobody's":      {ok(`{}`), refused(unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), []string{accountPath}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{
				accountPath: test.account, contactsPath: {http.StatusNoContent, ""}, webhooksPath: {http.StatusForbidden, `{}`},
			}, func(t *testing.T, executor integrations.Executor, c *crm) {
				assert.Empty(t, cmp.Diff(test.want, check(t, executor, credentials), protocmp.Transform()))
				assert.Equal(t, test.sent, c.sent)
			})
		})
	}
}

func TestAnAccountThatIsNotNamedFailsTheCheck(t *testing.T) {
	for name, answer := range map[string]reply{"no content": {http.StatusNoContent, ""}, "an id below zero": ok(`{"id":-1,"currency":"RUB"}`)} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{accountPath: answer}, func(t *testing.T, executor integrations.Executor, c *crm) {
				_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Access: integrations.ByCredentials(credentials)},
				})
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{accountPath}, c.sent)
			})
		})
	}
}

func TestOnlyAnAccountOfTheServiceIsCalled(t *testing.T) {
	for name, account := range map[string]map[string]string{
		"no address":          {"domain": "", "accessToken": "example-access-token"},
		"another site":        {"domain": "example.com", "accessToken": "example-access-token"},
		"the service itself":  {"domain": "amocrm.ru", "accessToken": "example-access-token"},
		"a longer host":       {"domain": "example.amocrm.ru.example.com", "accessToken": "example-access-token"},
		"a path":              {"domain": "example.amocrm.ru/path", "accessToken": "example-access-token"},
		"a port":              {"domain": "example.amocrm.ru:8443", "accessToken": "example-access-token"},
		"a user":              {"domain": "user@example.amocrm.ru", "accessToken": "example-access-token"},
		"a scheme":            {"domain": "https://example.amocrm.ru", "accessToken": "example-access-token"},
		"a host of two parts": {"domain": "a.b.amocrm.ru", "accessToken": "example-access-token"},
		"no token":            {"domain": host, "accessToken": " "},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				want := &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
				}
				assert.Empty(t, cmp.Diff(want, check(t, executor, account), protocmp.Transform()))
				assert.Empty(t, c.sent)
			})
		})
	}
}

func TestTheAddressOfAnAccountIsReadInAnyCase(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *crm) {
		report := check(t, executor, map[string]string{"domain": " Example.amoCRM.ru ", "accessToken": " example-access-token "})
		assert.Equal(t, "42", report.GetAccountId())
	})
}

func request(account, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), request("42", checkpoint, window))
	require.NoError(t, err)
	return page
}

// contacts is a page of these contacts, and next tells of one after it.
func contacts(next bool, rows ...any) reply {
	links := object{}
	if next {
		links["next"] = object{"href": "https://example.amocrm.ru/api/v4/contacts?page=2"}
	}
	return ok(jsontest.Of(object{"_links": links, "_embedded": object{"contacts": append(list{}, rows...)}}))
}

func changedAt(id, at int) object {
	return object{"id": id, "account_id": 42, "updated_at": at}
}

type entry struct{ id, at int }

// book is an account's contacts, listed as amoCRM lists them: filtered, ordered and paged by number.
type book struct {
	entries []entry
	// noFilter is an account without the filtering add-on, which ignores a filter.
	noFilter bool
	// afterFrom leaves out the contacts changed at the very time the filter starts.
	afterFrom bool
	asked     []url.Values
}

func contactsOf(count int, at func(id int) int) *book {
	b := &book{}
	for id := 1; id <= count; id++ {
		b.entries = append(b.entries, entry{id, at(id)})
	}
	return b
}

func (b *book) drop(ids ...int) {
	b.entries = slices.DeleteFunc(b.entries, func(e entry) bool { return slices.Contains(ids, e.id) })
}

func (b *book) list(query url.Values) reply {
	number := func(name string) int {
		value, _ := strconv.Atoi(query.Get(name))
		return value
	}
	found := slices.DeleteFunc(slices.Clone(b.entries), func(e entry) bool {
		if b.noFilter {
			return false
		}
		from := number("filter[updated_at][from]")
		return query.Has("filter[updated_at][from]") && (e.at < from || b.afterFrom && e.at == from) ||
			query.Has("filter[updated_at][to]") && e.at > number("filter[updated_at][to]")
	})
	slices.SortFunc(found, func(x, y entry) int {
		if query.Has("order[updated_at]") && x.at != y.at {
			return x.at - y.at
		}
		return x.id - y.id
	})
	limit, page := number("limit"), number("page")
	start := min((page-1)*limit, len(found))
	end := min(start+limit, len(found))
	if start == end {
		return reply{http.StatusNoContent, ""}
	}
	var rows list
	for _, e := range found[start:end] {
		rows = append(rows, changedAt(e.id, e.at))
	}
	return contacts(end < len(found), rows...)
}

func imported(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

func TestContactsAreReadWithTheirFields(t *testing.T) {
	page := contacts(false,
		json.RawMessage(`{"id":7,"account_id":42,"name":"Ada Lovelace","first_name":"Ada","last_name":"Lovelace","responsible_user_id":3,"updated_at":100,
		 "_embedded":{"tags":[{"id":1,"name":"Hot"},{"id":2,"name":"VIP"}]},"custom_fields_values":[
		 {"field_id":1,"field_name":"Телефон","field_code":"PHONE","values":[{"value":"ext. 12"},{"value":"+44 20 7946 0958"}]},
		 {"field_id":2,"field_name":"Email","field_code":"EMAIL","values":[{"value":"ada@example.com","enum_code":"WORK"}]},
		 {"field_id":3,"field_name":"Position","field_code":"POSITION","values":[{"value":"Engineer"}]},
		 {"field_id":4,"field_name":"Бюджет","values":[{"value":1200.5}]},
		 {"field_id":5,"field_name":"Topics","values":[{"value":"News"},{"value":""},{"value":"Offers"}]},
		 {"field_id":6,"field_name":"Agreed","values":[{"value":true}]},
		 {"field_id":7,"field_name":"Scan","values":[{"value":{"file_uuid":"x"}}]},
		 {"field_id":8,"field_name":"Born","field_type":"birthday","values":[{"value":689115600}]},
		 {"field_id":9,"field_name":"Since","field_type":"date","values":[{"value":689115600}]},
		 {"field_id":10,"field_name":"Call at","field_type":"date_time","values":[{"value":689115600}]},
		 {"field_id":11,"field_name":"Sizes","values":[{"value":38},{"value":39.5}]},
		 {"field_name":"Unnumbered","values":[{"value":"x"}]}]}`),
		json.RawMessage(`{"id":8,"account_id":42,"name":"Grace","updated_at":101,
		 "custom_fields_values":[{"field_id":1,"field_name":"Телефон","field_code":"PHONE","values":[{"value":"8 (900) 000-00-00"}]}]}`),
		json.RawMessage(`{"id":9,"account_id":42,"name":"Call +7 000","updated_at":101}`),
		json.RawMessage(`{"id":10,"account_id":42,"is_deleted":true,"updated_at":102}`),
		json.RawMessage(`{"id":11,"account_id":42,"name":"Ada Byron","first_name":"Ada"}`),
		json.RawMessage(`{"id":12,"account_id":42,"name":"Ada Byron","last_name":"Byron"}`),
	)
	each(t, map[string]reply{contactsPath: page}, func(t *testing.T, executor integrations.Executor, c *crm) {
		// None has an email subscription: amoCRM records no consent.
		want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
			imported(&v1.Customer{
				ExternalId: "7", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace",
				Properties: map[string]*structpb.Value{
					"custom.owner_id": structpb.NewStringValue("3"), "custom.labels": structpb.NewStringValue("Hot, VIP"),
					"custom.position_3": structpb.NewStringValue("Engineer"), "custom.field_4": structpb.NewNumberValue(1200.5),
					"custom.topics_5": structpb.NewStringValue("News, Offers"), "custom.agreed_6": structpb.NewBoolValue(true),
					"custom.sizes_11": structpb.NewStringValue("38, 39.5"),
				},
			}),
			// The phone was typed without its plus.
			imported(&v1.Customer{ExternalId: "8", Phone: "+79000000000", FirstName: "Grace"}),
			imported(&v1.Customer{ExternalId: "9"}),
			imported(&v1.Customer{ExternalId: "11", FirstName: "Ada"}),
			imported(&v1.Customer{ExternalId: "12", LastName: "Byron"}),
		}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, "", nil), protocmp.Transform()))
		assert.Equal(t, []string{contactsPath}, c.sent)
		assert.Equal(t, url.Values{"order[id]": {"asc"}, "limit": {"100"}, "page": {"1"}}, c.queries[contactsPath])
	})
}

func TestALongValueIsLeftOut(t *testing.T) {
	longest := strings.Repeat("a", 512)
	row := func(id int, label, position string) object {
		return object{
			"id": id, "account_id": 42, "_embedded": object{"tags": list{object{"name": label}}},
			"custom_fields_values": list{object{"field_id": 3, "field_name": "Position", "values": list{object{"value": position}}}},
		}
	}
	each(t, map[string]reply{contactsPath: contacts(false, row(1, longest, longest+"a"), row(2, longest+"a", longest))},
		func(t *testing.T, executor integrations.Executor, _ *crm) {
			want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
				imported(&v1.Customer{ExternalId: "1", Properties: map[string]*structpb.Value{"custom.labels": structpb.NewStringValue(longest)}}),
				imported(&v1.Customer{ExternalId: "2", Properties: map[string]*structpb.Value{"custom.position_3": structpb.NewStringValue(longest)}}),
			}}
			assert.Empty(t, cmp.Diff(want, read(t, executor, "", nil), protocmp.Transform()))
		})
}

// drain reads the stream to its end, changing the account after a page, and tells which contacts came.
func drain(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, change func(page int)) map[string]bool {
	t.Helper()
	seen, checkpoint := map[string]bool{}, ""
	for number := 1; number <= 100; number++ {
		page := read(t, executor, checkpoint, window)
		require.Nil(t, page.GetIssue(), "page %d", number)
		assert.LessOrEqual(t, len(page.GetOperations()), 100, "page %d", number)
		for _, operation := range page.GetOperations() {
			seen[operation.GetCustomer().GetExternalId()] = true
		}
		if page.GetComplete() {
			return seen
		}
		checkpoint = string(page.GetCheckpoint())
		change(number)
	}
	require.FailNow(t, "the read does not end", "after %d contacts, at %s", len(seen), checkpoint)
	return nil
}

func TestNoContactIsPassedOver(t *testing.T) {
	// The seconds from 1000 to 2000, as amoCRM keeps no parts of one.
	window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40.7Z", UpdatedUntil: "1970-01-01T00:33:19.2Z"}
	oneSecond := func(int) int { return 1005 }
	spread := func(id int) int { return 1000 + id/150 }
	ids := func(from, to int) (ids []int) {
		for id := from; id <= to; id++ {
			ids = append(ids, id)
		}
		return ids
	}
	for name, test := range map[string]struct {
		window  *v1.ImportReadWindow
		account func() *book
		after   int
		drop    []int
	}{
		"all":                         {nil, func() *book { return contactsOf(250, oneSecond) }, 0, nil},
		"all, one left":               {nil, func() *book { return contactsOf(250, oneSecond) }, 1, []int{5}},
		"all, the last read left":     {nil, func() *book { return contactsOf(250, oneSecond) }, 2, []int{200}},
		"all, many left":              {nil, func() *book { return contactsOf(900, oneSecond) }, 4, ids(1, 250)},
		"all, without filtering":      {nil, func() *book { b := contactsOf(250, spread); b.noFilter = true; return b }, 1, []int{5}},
		"changes":                     {window, func() *book { return contactsOf(450, spread) }, 0, nil},
		"changes within one second":   {window, func() *book { return contactsOf(350, oneSecond) }, 2, []int{5}},
		"changes, the start left out": {window, func() *book { b := contactsOf(350, oneSecond); b.afterFrom = true; return b }, 2, []int{150}},
		// The second before the start is asked for too, or an account that leaves the start out would give none of these.
		"changes at the start": {window, func() *book {
			b := contactsOf(350, func(int) int { return 1000 })
			b.afterFrom = true
			return b
		}, 0, nil},
		"changes at the end": {window, func() *book { return contactsOf(350, func(int) int { return 2000 }) }, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				c.book = test.account()
				seen := drain(t, executor, test.window, func(page int) {
					if page == test.after {
						c.book.drop(test.drop...)
					}
				})
				var passedOver []int
				for _, e := range c.book.entries {
					if !seen[strconv.Itoa(e.id)] {
						passedOver = append(passedOver, e.id)
					}
				}
				assert.Empty(t, passedOver)
				until := ""
				if test.window != nil {
					until = "2000"
				}
				for _, query := range c.book.asked {
					assert.Equal(t, until, query.Get("filter[updated_at][to]"))
					assert.Equal(t, test.window != nil, query.Has("filter[updated_at][from]"))
				}
			})
		})
	}
}

func TestWhereAPageGoesOn(t *testing.T) {
	// The seconds from 1000 to 2000.
	window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"}
	at := func(checkpoint string, ids ...int) *v1.ReadImportPageResponse {
		page := &v1.ReadImportPageResponse{Checkpoint: []byte(checkpoint), Complete: checkpoint == ""}
		for _, id := range ids {
			page.Operations = append(page.Operations, imported(&v1.Customer{ExternalId: strconv.Itoa(id)}))
		}
		return page
	}
	issue := func(kind v1.IssueKind) *v1.ReadImportPageResponse {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: kind}}
	}
	throttled := reply{http.StatusTooManyRequests, `{}`}
	for name, test := range map[string]struct {
		window     *v1.ImportReadWindow
		checkpoint string
		pages      map[string]reply
		want       *v1.ReadImportPageResponse
	}{
		"nothing, whatever comes after it": {nil, "", map[string]reply{"1": contacts(true)}, at("")},
		"the page before is refused": {
			nil, `{"p":2,"i":5}`, map[string]reply{"1": throttled, "2": contacts(false, changedAt(6, 1))}, issue(v1.IssueKind_ISSUE_KIND_THROTTLED),
		},
		"all of the first page is new": {
			nil, `{"p":2,"i":5}`, map[string]reply{"1": contacts(true, changedAt(6, 1), changedAt(7, 1)), "2": contacts(false, changedAt(8, 1))}, at(`{"p":2,"i":7}`, 6, 7),
		},
		"the page before is empty": {
			nil, `{"p":3,"i":5}`, map[string]reply{"2": contacts(false), "3": contacts(false)}, at(`{"p":2,"i":5}`),
		},
		"the page before starts at the last one read": {
			nil, `{"p":3,"i":5}`, map[string]reply{"2": contacts(true, changedAt(5, 1)), "3": contacts(false, changedAt(6, 1))}, at("", 6),
		},
		"changes refused":                  {window, "", map[string]reply{"1": throttled}, issue(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"no changes, whatever comes after": {window, "", map[string]reply{"1": contacts(true)}, at("")},
		"the last changes":                 {window, "", map[string]reply{"1": contacts(false, changedAt(6, 1500))}, at("", 6)},
		"changes of a later second":        {window, "", map[string]reply{"1": contacts(true, changedAt(6, 1500))}, at(`{"f":1500,"p":1}`, 6)},
		"changes of the same second":       {window, "", map[string]reply{"1": contacts(true, changedAt(6, 1000))}, at(`{"f":1000,"p":2,"i":6}`, 6)},
		"the changes before are refused": {
			window, `{"f":1000,"p":2,"i":5}`, map[string]reply{"1": throttled, "2": contacts(false, changedAt(6, 1000))}, issue(v1.IssueKind_ISSUE_KIND_THROTTLED),
		},
		"no changes before": {
			window, `{"f":1000,"p":2,"i":5}`, map[string]reply{"1": contacts(false), "2": contacts(false)}, at(`{"f":1000,"p":1}`),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				c.pages = test.pages
				assert.Empty(t, cmp.Diff(test.want, read(t, executor, test.checkpoint, test.window), protocmp.Transform()))
			})
		})
	}
}

func TestAPageBeforeThatIsOutOfOrderFailsThePage(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
		c.pages = map[string]reply{"1": contacts(true, changedAt(5, 1), changedAt(4, 1)), "2": contacts(false, changedAt(6, 1))}
		_, err := executor.ReadImportPage(t.Context(), request("42", `{"p":2,"i":5}`, nil))
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{contactsPath, contactsPath}, c.sent)
	})
}

func TestAnImportIsRefused(t *testing.T) {
	for name, test := range map[string]struct {
		reply   reply
		account string
		want    v1.IssueKind
	}{
		"throttled":       {reply{429, `{}`}, "42", v1.IssueKind_ISSUE_KIND_THROTTLED},
		"another account": {contacts(false, changedAt(1, 5)), "43", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{contactsPath: test.reply}, func(t *testing.T, executor integrations.Executor, _ *crm) {
				page, err := executor.ReadImportPage(t.Context(), request(test.account, "", nil))
				require.NoError(t, err)
				want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: test.want}}
				assert.Empty(t, cmp.Diff(want, page, protocmp.Transform()))
			})
		})
	}
}

// Without the filtering add-on the changes cannot be read, and the read does not go round.
func TestChangesAreNotReadWithoutFiltering(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
		c.book = contactsOf(250, func(id int) int { return id })
		c.book.noFilter = true
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:01:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"})
		want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}
		assert.Empty(t, cmp.Diff(want, page, protocmp.Transform()))
		assert.Len(t, c.book.asked, 1)
	})
}

func TestAPeriodOrACheckpointThatCannotBeReadIsUnsupported(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"}
	for name, test := range map[string]struct {
		checkpoint string
		window     *v1.ImportReadWindow
	}{
		"no start":                        {"", &v1.ImportReadWindow{UpdatedUntil: "1970-01-01T00:33:20Z"}},
		"no end":                          {"", &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40Z"}},
		"an end before the start":         {"", &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:33:20Z", UpdatedUntil: "1970-01-01T00:16:40Z"}},
		"a checkpoint of another shape":   {"x", nil},
		"a checkpoint without a page":     {`{"i":5}`, nil},
		"a checkpoint before the changes": {`{"f":999,"p":1}`, window},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
				assert.Empty(t, cmp.Diff(want, read(t, executor, test.checkpoint, test.window), protocmp.Transform()))
				assert.Empty(t, c.sent)
			})
		})
	}
}

func TestAListThatCannotBeTrustedFailsThePage(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"}
	for name, test := range map[string]struct {
		rows   list
		window *v1.ImportReadWindow
	}{
		"out of order":                   {list{changedAt(2, 5), changedAt(1, 5)}, nil},
		"changes out of order":           {list{changedAt(1, 1002), changedAt(2, 1001)}, window},
		"a contact without its account":  {list{object{"id": 1}}, nil},
		"a contact without an id of its": {list{object{"account_id": 42}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{contactsPath: contacts(false, test.rows...)}, func(t *testing.T, executor integrations.Executor, c *crm) {
				_, err := executor.ReadImportPage(t.Context(), request("42", "", test.window))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{contactsPath}, c.sent)
			})
		})
	}
}

func subscribeTo(account string, active bool) *v1.TopicSubscriptionRequest {
	return &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "deals", Url: address,
		Active: active, VerificationSettings: map[string]string{"webhookToken": secret},
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), subscribeTo("42", active))
	require.NoError(t, err)
	return response
}

// withToken is a webhook's address with the token in it, however the address is spelled.
func withToken(place, token string) string {
	return place + "?" + url.Values{"token": {token}}.Encode()
}

// hooks is the account's list of webhooks, of which it has total.
func hooks(total int, rows ...any) reply {
	return ok(jsontest.Of(object{"_total_items": total, "_embedded": object{"webhooks": append(list{}, rows...)}}))
}

func TestDealSubscription(t *testing.T) {
	events := list{"add_lead", "status_lead"}
	hook := func(destination string, disabled bool) object {
		return object{"destination": destination, "disabled": disabled, "settings": events}
	}
	post := func(destination string) object { return object{"destination": destination, "settings": events} }
	remove := func(destination string) object { return object{"destination": destination} }
	const elsewhere = "https://example.com/other"
	wanted, old := withToken(address, secret), withToken(address, "old")
	for name, test := range map[string]struct {
		hooks  list
		active bool
		want   []string
		bodies []object
	}{
		"created":             {list{hook(elsewhere, false)}, true, []string{createPath}, []object{post(wanted)}},
		"kept":                {list{hook(wanted, false)}, true, nil, nil},
		"replaced token":      {list{hook(old, false)}, true, []string{createPath, removePath}, []object{post(wanted), remove(old)}},
		"turned off":          {list{hook(wanted, true)}, true, []string{removePath, createPath}, []object{remove(wanted), post(wanted)}},
		"removed":             {list{hook(wanted, false), hook(elsewhere, false)}, false, []string{removePath}, []object{remove(wanted)}},
		"nothing to remove":   {nil, false, nil, nil},
		"written another way": {list{hook(withToken("https://EXAMPLE.com:443/hook/", secret), false)}, true, nil, nil},
		// A webhook that is started anew keeps its destination as the account wrote it.
		"turned off, written another way": {list{hook(withToken("https://EXAMPLE.com:443/hook", secret), true)}, true, []string{removePath, createPath},
			[]object{remove(withToken("https://EXAMPLE.com:443/hook", secret)), post(withToken("https://EXAMPLE.com:443/hook", secret))}},
		"removed, written another way": {list{hook(withToken("https://EXAMPLE.com:443/hook", "old"), false)}, false, []string{removePath},
			[]object{remove(withToken("https://EXAMPLE.com:443/hook", "old"))}},
		"without the events": {list{object{"destination": wanted, "settings": list{"add_lead"}}}, true, []string{removePath, createPath},
			[]object{remove(wanted), post(wanted)}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{
				webhooksPath: hooks(len(test.hooks), test.hooks...), createPath: {http.StatusCreated, `{}`}, removePath: {http.StatusNoContent, ""},
			}, func(t *testing.T, executor integrations.Executor, c *crm) {
				assert.Empty(t, cmp.Diff(&v1.TopicSubscriptionResponse{}, subscribe(t, executor, test.active), protocmp.Transform()))
				assert.Equal(t, append([]string{accountPath, webhooksPath}, test.want...), c.sent)
				require.Len(t, c.bodies, len(test.bodies))
				for i, body := range test.bodies {
					jsontest.Same(t, []byte(c.bodies[i]), jsontest.Of(body))
				}
			})
		})
	}
}

// A webhook that is turned off and is gone by its removal is made all the same.
func TestAWebhookGoneBeforeItIsStartedAnew(t *testing.T) {
	off := hooks(1, object{"destination": withToken(address, secret), "disabled": true, "settings": list{"add_lead", "status_lead"}})
	each(t, map[string]reply{webhooksPath: off, createPath: {http.StatusCreated, `{}`}, removePath: {http.StatusNotFound, `{}`}},
		func(t *testing.T, executor integrations.Executor, c *crm) {
			assert.Empty(t, cmp.Diff(&v1.TopicSubscriptionResponse{}, subscribe(t, executor, true), protocmp.Transform()))
			assert.Equal(t, []string{accountPath, webhooksPath, removePath, createPath}, c.sent)
		})
}

// refusedSubscription is an answer with an issue and no settings.
func refusedSubscription(kind v1.IssueKind) *v1.TopicSubscriptionResponse {
	return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: kind}}
}

func TestAListWithoutSomeOfItsWebhooksIsAnIssue(t *testing.T) {
	listed := hooks(2, object{"destination": withToken(address, "old"), "settings": list{}})
	for name, test := range map[string]struct {
		active bool
		sent   []string
	}{
		"turned on":  {true, []string{accountPath, webhooksPath}},
		"turned off": {false, []string{accountPath, webhooksPath, removePath}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{webhooksPath: listed, removePath: {http.StatusNoContent, ""}},
				func(t *testing.T, executor integrations.Executor, c *crm) {
					want := refusedSubscription(v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED)
					assert.Empty(t, cmp.Diff(want, subscribe(t, executor, test.active), protocmp.Transform()))
					assert.Equal(t, test.sent, c.sent)
				})
		})
	}
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	off := hooks(1, object{"destination": withToken(address, secret), "disabled": true, "settings": list{"add_lead", "status_lead"}})
	for name, test := range map[string]struct {
		account string
		listed  reply
		want    v1.IssueKind
		sent    []string
	}{
		"not allowed": {"42", reply{http.StatusNoContent, ""}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
			[]string{accountPath, webhooksPath, createPath}},
		"another account": {"43", reply{http.StatusNoContent, ""}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{accountPath}},
		// Posted without the removal, the webhook would stay turned off.
		"not removed first": {"42", off, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{accountPath, webhooksPath, removePath}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{webhooksPath: test.listed, createPath: {http.StatusForbidden, `{}`}, removePath: {http.StatusTooManyRequests, `{}`}},
				func(t *testing.T, executor integrations.Executor, c *crm) {
					response, err := executor.SetTopicSubscription(t.Context(), subscribeTo(test.account, true))
					require.NoError(t, err)
					assert.Empty(t, cmp.Diff(refusedSubscription(test.want), response, protocmp.Transform()))
					assert.Equal(t, test.sent, c.sent)
				})
		})
	}
}

func TestATimedOutSubscriptionIsUnavailable(t *testing.T) {
	want := refusedSubscription(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
	sent := []string{accountPath, webhooksPath, createPath}
	t.Run("out of time", func(t *testing.T) {
		each(t, map[string]reply{webhooksPath: {http.StatusNoContent, ""}}, func(t *testing.T, executor integrations.Executor, c *crm) {
			c.hangs = createPath
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			response, err := executor.SetTopicSubscription(ctx, subscribeTo("42", true))
			require.NoError(t, err)
			assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
			assert.Equal(t, sent, c.sent)
		})
	})
	// Over gRPC a caller that stops gets no answer, so this is the embedded adapter's alone.
	t.Run("stopped", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		c := &crm{replies: map[string]reply{webhooksPath: {http.StatusNoContent, ""}}, hangs: createPath}
		registry := executor.NewRegistry()
		require.NoError(t, registry.Register(amocrm.New(&http.Client{Transport: stopsAtAWrite{c, stop}})))
		response, err := registry.SetTopicSubscription(ctx, subscribeTo("42", true))
		require.NoError(t, err)
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
		assert.Equal(t, sent, c.sent)
	})
}

// stopsAtAWrite stops the caller's context while the webhook is being created.
type stopsAtAWrite struct {
	crm  *crm
	stop context.CancelFunc
}

func (s stopsAtAWrite) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		s.stop()
	}
	return s.crm.RoundTrip(req)
}

func callback(token string, form url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion}, Method: http.MethodPost,
		Url: withToken(address, token), Body: []byte(form.Encode()), Settings: map[string]string{"webhookToken": secret},
		Headers: []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}},
	}
}

func deliver(t *testing.T, executor integrations.Executor, token string, form url.Values) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), callback(token, form))
	require.NoError(t, err)
	return response
}

var (
	added = url.Values{"leads[add][0][id]": {"12"}, "leads[add][0][name]": {"Secret plan"}, "account[id]": {"42"}}
	moved = movedTo(5, 100)
)

// movedTo is the webhook of a move of the deal within its pipeline.
func movedTo(status, at int) url.Values {
	return url.Values{
		"leads[status][0][id]": {"12"}, "leads[status][0][status_id]": {strconv.Itoa(status)},
		"leads[status][0][pipeline_id]": {"2"}, "leads[status][0][last_modified]": {strconv.Itoa(at)},
	}
}

func TestADeliveryIsCheckedByItsToken(t *testing.T) {
	const (
		verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	)
	// without is the webhook of a move that lacks a field.
	without := func(field string) url.Values {
		form := maps.Clone(moved)
		delete(form, "leads[status][0]["+field+"]")
		return form
	}
	many := url.Values{}
	for i := range 101 {
		many.Set(fmt.Sprintf("leads[add][%d][id]", i), "12")
	}
	for name, test := range map[string]struct {
		token      string
		form       url.Values
		outcome    v1.CallbackOutcome
		references []*v1.NotificationReference
	}{
		"added": {secret, added, verified, []*v1.NotificationReference{{Kind: "created", Id: "12", DeliveryId: "12:created"}}},
		"moved": {secret, moved, verified, []*v1.NotificationReference{{Kind: "status", Id: "12", DeliveryId: "12:status:2:5:100"}}},
		"two deals": {secret, url.Values{
			"leads[status][0][id]": {"12"}, "leads[status][0][status_id]": {"5"}, "leads[status][0][pipeline_id]": {"2"}, "leads[status][0][last_modified]": {"1"},
			"leads[status][1][id]": {"13"}, "leads[status][1][status_id]": {"6"}, "leads[status][1][pipeline_id]": {"3"}, "leads[status][1][last_modified]": {"4"},
		}, verified, []*v1.NotificationReference{
			{Kind: "status", Id: "12", DeliveryId: "12:status:2:5:1"}, {Kind: "status", Id: "13", DeliveryId: "13:status:3:6:4"},
		}},
		"a move to no stage":    {secret, without("status_id"), malformed, nil},
		"a move in no pipeline": {secret, without("pipeline_id"), malformed, nil},
		"a move at no time":     {secret, without("last_modified"), malformed, nil},
		"a contact":             {secret, url.Values{"contacts[add][0][id]": {"12"}}, unsupported, nil},
		"a wrong token":         {"guess", added, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, nil},
		"not an id":             {secret, url.Values{"leads[add][0][id]": {"x"}}, malformed, nil},
		"an id of nothing":      {secret, url.Values{"leads[add][0][id]": {"0"}}, malformed, nil},
		"too many deals":        {secret, many, malformed, nil},
		"empty":                 {secret, url.Values{}, malformed, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				response := deliver(t, executor, test.token, test.form)
				assert.Equal(t, test.outcome, response.GetOutcome())
				references := response.GetBusinessEvents().GetNotificationReferences()
				assert.Empty(t, cmp.Diff(test.references, references, protocmp.Transform(), protocmp.IgnoreFields(&v1.NotificationReference{}, "facts")))
				for _, reference := range references {
					var facts object
					require.NoError(t, json.Unmarshal(reference.GetFacts(), &facts))
					for name, value := range facts {
						assert.NotContains(t, fmt.Sprint(value), "Secret plan", name)
					}
				}
				assert.Empty(t, c.sent)
			})
		})
	}
}

func TestABodyThatIsNoFormIsMalformed(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *crm) {
		req := callback(secret, added)
		req.Body = append(req.Body, "&%zz"...)
		response, err := executor.VerifyCallback(t.Context(), req)
		require.NoError(t, err)
		want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}

func TestAHundredDealsAreTaken(t *testing.T) {
	form := url.Values{}
	for i := range 100 {
		form.Set(fmt.Sprintf("leads[add][%d][id]", i), strconv.Itoa(i+1))
	}
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *crm) {
		assert.Len(t, deliver(t, executor, secret, form).GetBusinessEvents().GetNotificationReferences(), 100)
	})
}

func TestADeliveryThatIsNotPostedIsMalformed(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *crm) {
		req := callback(secret, added)
		req.Method = http.MethodGet
		response, err := executor.VerifyCallback(t.Context(), req)
		require.NoError(t, err)
		want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *crm) {
				// An empty token is the one that equals it.
				req := callback("", added)
				req.Settings = settings
				response, err := executor.VerifyCallback(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

// tryResolve delivers a webhook and resolves what it refers to.
func tryResolve(t *testing.T, executor integrations.Executor, account string, form url.Values) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	references := deliver(t, executor, secret, form).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: references[0],
	})
}

func resolve(t *testing.T, executor integrations.Executor, account string, form url.Values) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := tryResolve(t, executor, account, form)
	require.NoError(t, err)
	return response
}

func lead(status int, people list) string {
	var closed any
	if status == 142 || status == 143 {
		closed = 1900
	}
	return jsontest.Of(object{
		"id": 12, "name": "Secret plan", "price": 300, "status_id": status, "pipeline_id": 2, "created_at": 1000, "updated_at": 2000,
		"closed_at": closed, "_embedded": object{"contacts": people},
	})
}

var (
	people = list{object{"id": 8, "is_main": false}, object{"id": 7, "is_main": true}}
	person = ok(`{"id":7,"name":"Ada","custom_fields_values":[{"field_id":2,"field_code":"EMAIL","values":[{"value":"ada@example.com"}]}]}`)
	// unnamed is a pipeline whose stages are not told.
	unnamed = ok(`{"id":2,"name":"Sales"}`)
)

func TestADealEventIsAboutItsMainContact(t *testing.T) {
	named := ok(`{"id":2,"name":"Sales","_embedded":{"statuses":[{"id":5,"name":"Contract"},{"id":142,"name":"Won"}]}}`)
	for name, test := range map[string]struct {
		form            url.Values
		status          int
		people          list
		pipeline        reply
		action, message string
		at              int64
		names           object
	}{
		"added":               {added, 5, people, named, "Deal Created", "12:created", 1000, object{"pipeline": "Sales", "stage": "Contract"}},
		"added as won":        {added, 142, people, named, "Deal Created", "12:created", 1000, object{"pipeline": "Sales", "stage": "Won"}},
		"stage":               {moved, 5, people, named, "Deal Stage Changed", "12:2:5:100", 100, object{"pipeline": "Sales", "stage": "Contract"}},
		"won":                 {movedTo(142, 1500), 142, people, named, "Deal Won", "12:won:1500", 1500, object{"pipeline": "Sales", "stage": "Won"}},
		"lost":                {movedTo(143, 1500), 143, people, named, "Deal Lost", "12:lost:1500", 1500, object{"pipeline": "Sales"}},
		"unknown status":      {movedTo(6, 100), 6, people, named, "Deal Stage Changed", "12:2:6:100", 100, object{"pipeline": "Sales"}},
		"its only contact":    {added, 5, list{object{"id": 7, "is_main": false}}, named, "Deal Created", "12:created", 1000, object{"pipeline": "Sales", "stage": "Contract"}},
		"a pipeline not seen": {added, 5, people, reply{http.StatusForbidden, `{}`}, "Deal Created", "12:created", 1000, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{leadPath: ok(lead(test.status, test.people)), contactPath: person, pipelinePath: test.pipeline},
				func(t *testing.T, executor integrations.Executor, c *crm) {
					items := resolve(t, executor, "42", test.form).GetOperations().GetItems()
					require.Len(t, items, 2)
					for _, item := range items {
						assert.Empty(t, item.GetUserId())
						assert.Equal(t, test.message, item.GetMessageId())
						assert.Equal(t, test.at, item.GetOccurredAt().GetSeconds())
					}
					jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
					assert.Equal(t, test.action, items[1].GetTrack().GetAction())
					properties := object{"currency": "RUB", "dealId": "12", "value": 300}
					maps.Copy(properties, test.names)
					jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(properties))
					assert.Equal(t, url.Values{"with": {"contacts"}}, c.queries[leadPath])
					assert.Equal(t, []string{accountPath, leadPath, contactPath, pipelinePath}, c.sent)
				})
		})
	}
}

// skipped is an answer that records nothing, and why.
func skipped(reason string) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	}}}
}

// The deal is read after both moves were made: only the later one is recorded, and once.
func TestTwoQuickMoves(t *testing.T) {
	each(t, map[string]reply{leadPath: ok(lead(142, people)), contactPath: person, pipelinePath: unnamed},
		func(t *testing.T, executor integrations.Executor, _ *crm) {
			first := resolve(t, executor, "42", movedTo(5, 100))
			assert.Empty(t, cmp.Diff(skipped("the deal has left that stage"), first, protocmp.Transform()))
			second := resolve(t, executor, "42", movedTo(142, 101)).GetOperations().GetItems()
			require.Len(t, second, 2)
			assert.Equal(t, "Deal Won", second[1].GetTrack().GetAction())
			assert.Equal(t, "12:won:101", second[1].GetMessageId())
		})
}

func TestAMoveOfADealThatHasMovedOn(t *testing.T) {
	for name, test := range map[string]struct {
		form             url.Values
		status, pipeline int
	}{
		"to another stage":                             {movedTo(5, 100), 6, 2},
		"to another pipeline":                          {movedTo(5, 100), 5, 3},
		"won, and then not":                            {movedTo(142, 100), 6, 2},
		"between two pipelines as won, and to a third": {movedFrom(142, 142, 100), 142, 3},
	} {
		t.Run(name, func(t *testing.T) {
			deal := jsontest.Edit(t, lead(test.status, people), jsontest.Replace("/pipeline_id", test.pipeline))
			each(t, map[string]reply{leadPath: ok(deal), contactPath: person, pipelinePath: unnamed},
				func(t *testing.T, executor integrations.Executor, _ *crm) {
					assert.Empty(t, cmp.Diff(skipped("the deal has left that stage"), resolve(t, executor, "42", test.form), protocmp.Transform()))
				})
		})
	}
}

func TestADealWithoutSomeOfItsDetails(t *testing.T) {
	bare := jsontest.Edit(t, lead(5, people), jsontest.Remove("/price"))
	each(t, map[string]reply{
		accountPath: ok(`{"id":42}`), leadPath: ok(bare), contactPath: person,
		pipelinePath: ok(`{"id":2,"name":"","_embedded":{"statuses":[{"id":5,"name":""}]}}`),
	}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		items := resolve(t, executor, "42", added).GetOperations().GetItems()
		require.Len(t, items, 2)
		jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"dealId":"12"}`)
	})
}

func TestADealThatCannotBeTrustedFailsTheEvent(t *testing.T) {
	for name, test := range map[string]struct {
		change jsontest.Change
		sent   []string
	}{
		"another deal":  {jsontest.Replace("/id", 13), []string{accountPath, leadPath}},
		"added at none": {jsontest.Replace("/created_at", 0), []string{accountPath, leadPath, contactPath}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{leadPath: ok(jsontest.Edit(t, lead(5, people), test.change)), contactPath: person, pipelinePath: unnamed},
				func(t *testing.T, executor integrations.Executor, c *crm) {
					_, err := tryResolve(t, executor, "42", added)
					require.ErrorContains(t, err, "failed")
					assert.Equal(t, test.sent, c.sent)
				})
		})
	}
}

func TestADealThatCannotBeRead(t *testing.T) {
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	waits := func(kind v1.IssueKind) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind}}
	}
	const (
		notFound = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		denied   = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED
	)
	gone, forbidden := reply{http.StatusNoContent, ""}, reply{http.StatusForbidden, `{}`}
	known := ok(lead(5, people))
	atLead, atContact := []string{accountPath, leadPath}, []string{accountPath, leadPath, contactPath}
	for name, test := range map[string]struct {
		account string
		replies map[string]reply
		want    *v1.ResolveNotificationResponse
		sent    []string
	}{
		"gone":                {"42", map[string]reply{leadPath: gone}, ignored(notFound), atLead},
		"no such address":     {"42", map[string]reply{leadPath: {http.StatusNotFound, `{}`}}, ignored(notFound), atLead},
		"deleted":             {"42", map[string]reply{leadPath: ok(jsontest.Edit(t, lead(5, people), jsontest.Add("/is_deleted", true)))}, ignored(notFound), atLead},
		"out of sight":        {"42", map[string]reply{leadPath: forbidden}, ignored(denied), atLead},
		"blocked":             {"42", map[string]reply{accountPath: forbidden, leadPath: forbidden}, waits(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED), []string{accountPath}},
		"another account":     {"43", map[string]reply{leadPath: known, contactPath: person}, waits(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), []string{accountPath}},
		"too fast":            {"42", map[string]reply{leadPath: {http.StatusTooManyRequests, `{}`}}, waits(v1.IssueKind_ISSUE_KIND_THROTTLED), atLead},
		"no contact":          {"42", map[string]reply{leadPath: ok(lead(5, list{}))}, skipped("the deal has no main contact"), atLead},
		"none of two is main": {"42", map[string]reply{leadPath: ok(lead(5, list{object{"id": 8}, object{"id": 7}}))}, skipped("the deal has no main contact"), atLead},
		"its contact gone":    {"42", map[string]reply{leadPath: known, contactPath: gone}, ignored(notFound), atContact},
		"no email":            {"42", map[string]reply{leadPath: known, contactPath: ok(`{"id":7}`)}, skipped("the deal's contact has no email address"), atContact},
		"names fail": {"42", map[string]reply{leadPath: known, contactPath: person, pipelinePath: {http.StatusInternalServerError, ``}},
			waits(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), append(slices.Clone(atContact), pipelinePath)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, c *crm) {
				assert.Empty(t, cmp.Diff(test.want, resolve(t, executor, test.account, moved), protocmp.Transform()))
				assert.Equal(t, test.sent, c.sent)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	c := &crm{replies: map[string]reply{contactsPath: {http.StatusNoContent, ""}, webhooksPath: {http.StatusNoContent, ""}}}
	require.NoError(t, registry.Register(amocrm.New(&http.Client{Transport: c})))
	integrationstest.SettingsVersions(t, registry, amocrm.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "42", report.GetAccountId())
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	lacking := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	end := &v1.ReadImportPageResponse{Complete: true}
	for name, test := range map[string]struct {
		reply reply
		want  *v1.ReadImportPageResponse
	}{
		"missing":    {ok(`{"_links":{}}`), lacking},
		"null":       {ok(`{"_links":{},"_embedded":{"contacts":null}}`), lacking},
		"empty":      {contacts(false), end},
		"no content": {reply{http.StatusNoContent, ""}, end},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{contactsPath: test.reply}, func(t *testing.T, executor integrations.Executor, _ *crm) {
				assert.Empty(t, cmp.Diff(test.want, read(t, executor, "", nil), protocmp.Transform()))
			})
		})
	}
}

// movedFrom is the webhook of a move that names the stage before it.
func movedFrom(from, status, at int) url.Values {
	form := movedTo(status, at)
	form.Set("leads[status][0][old_status_id]", strconv.Itoa(from))
	return form
}

func TestWonDeals(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{OneCurrency: true, WholeAmounts: true}, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		status := func(won bool) int {
			if won {
				return 142
			}
			return 5
		}
		last, before := history.Moves[len(history.Moves)-1], 4
		if len(history.Moves) > 1 {
			before = status(history.Moves[len(history.Moves)-2].Won)
		}
		pipeline := func(move integrationstest.DealMove) int {
			if move.Elsewhere {
				return 3
			}
			return 2
		}
		form := movedFrom(before, status(last.Won), int(last.At.Unix()))
		form.Set("leads[status][0][pipeline_id]", strconv.Itoa(pipeline(last)))
		if history.Edited {
			form = url.Values{"leads[update][0][id]": {"12"}, "leads[update][0][status_id]": {strconv.Itoa(status(last.Won))}}
		}
		if len(history.Later) != 0 {
			last = history.Later[len(history.Later)-1]
		}
		contacts, price := people, json.Number("0")
		if history.Nobody {
			contacts = list{}
		}
		if history.Amount != "" {
			price = json.Number(history.Amount)
		}
		return integrationstest.DealReport{
			Provider: amocrm.New(&http.Client{Transport: &crm{replies: map[string]reply{
				accountPath: ok(jsontest.Of(object{"id": 42, "currency": history.Currency})),
				leadPath: ok(jsontest.Of(object{
					"id": 12, "price": price, "status_id": status(last.Won), "pipeline_id": pipeline(last), "created_at": 1000, "_embedded": object{"contacts": contacts},
				})),
				contactPath: person, pipelinePath: unnamed,
				"GET /api/v4/leads/pipelines/3": ok(`{"id":3,"name":"Support"}`),
			}}}),
			Callback: callback(secret, form),
			Resolve: &v1.ResolveNotificationRequest{
				Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: "42", Access: integrations.ByCredentials(credentials)},
			},
		}
	})
}

func TestWhatADealEventSaysOfWinning(t *testing.T) {
	addedAsWon := url.Values{"leads[add][0][id]": {"12"}, "leads[add][0][status_id]": {"142"}}
	left := &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: "12", LeftAt: &timestamppb.Timestamp{Seconds: 1500}}}
	for name, test := range map[string]struct {
		form   url.Values
		status int
		want   *v1.EventSourceTrack
	}{
		"added as won": {addedAsWon, 142, &v1.EventSourceTrack{Action: "Deal Created", Deal: &v1.EventSourceTrack_DealWon{
			DealWon: &v1.DealWon{ExternalId: "12", WonAt: &timestamppb.Timestamp{Seconds: 1000}, Amount: "300", Currency: "RUB"},
		}}},
		"lost": {movedFrom(142, 143, 1500), 143, &v1.EventSourceTrack{Action: "Deal Lost", Deal: left}},
		// The stage has the same id in every pipeline.
		"won in another pipeline":        {movedFrom(142, 142, 1500), 142, &v1.EventSourceTrack{Action: "Deal Stage Changed"}},
		"left, and moved on before read": {movedFrom(142, 5, 1500), 6, &v1.EventSourceTrack{Action: "Deal Stage Changed", Deal: left}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{leadPath: ok(lead(test.status, people)), contactPath: person, pipelinePath: unnamed},
				func(t *testing.T, executor integrations.Executor, _ *crm) {
					items := resolve(t, executor, "42", test.form).GetOperations().GetItems()
					require.Len(t, items, 2)
					assert.Empty(t, cmp.Diff(test.want, items[1].GetTrack(), protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
				})
		})
	}
}
