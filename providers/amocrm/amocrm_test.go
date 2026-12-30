package amocrm_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/amocrm"
)

const (
	host   = "example.amocrm.ru"
	secret = "ABCDEFGHIJKLMNOPQRSTUVWX23"
)

var credentials = map[string]string{"domain": host, "accessToken": "example-access-token"}

type reply struct {
	status int
	body   string
}

func ok(body string) reply { return reply{200, body} }

const info = `{"id":42,"currency":"RUB"}`

// crm answers "METHOD /path" of one account and keeps what it was sent.
type crm struct {
	replies map[string]reply
	sent    []string
	bodies  []string
	queries map[string]url.Values
	// book, when set, answers the list of contacts.
	book *book
}

func (c *crm) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != host || req.Header.Get("Authorization") != "Bearer example-access-token" {
		return nil, fmt.Errorf("unexpected host or token")
	}
	call := req.Method + " " + req.URL.Path
	c.sent = append(c.sent, call)
	if c.queries == nil {
		c.queries = map[string]url.Values{}
	}
	c.queries[call] = req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		c.bodies = append(c.bodies, strings.TrimSpace(string(body)))
	}
	answer, known := c.replies[call]
	if c.book != nil && call == "GET /api/v4/contacts" {
		c.book.asked = append(c.book.asked, req.URL.Query())
		answer, known = c.book.list(req.URL.Query()), true
	}
	if !known && call == "GET /api/v4/account" {
		answer, known = ok(info), true
	}
	if !known {
		answer = reply{404, `{}`}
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
			if err := registry.Register(amocrm.New(&http.Client{Transport: c})); err != nil {
				t.Fatal(err)
			}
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
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestConnectionCheck(t *testing.T) {
	for status, want := range map[int]v1.IssueKind{
		200: v1.IssueKind_ISSUE_KIND_UNSPECIFIED, 302: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 401: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		402: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
	} {
		each(t, map[string]reply{
			"GET /api/v4/account": {status, info}, "GET /api/v4/contacts": {204, ""}, "GET /api/v4/webhooks": {403, `{}`},
		}, func(t *testing.T, executor integrations.Executor, _ *crm) {
			report := check(t, executor, credentials)
			if report.GetIssue().GetKind() != want {
				t.Fatalf("%d: %v", status, report)
			}
			if want == 0 && (report.GetAccountId() != "42" ||
				report.GetImportStreams()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE ||
				report.GetSubscriptionTopics()[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED) {
				t.Errorf("report = %v", report)
			}
		})
	}
}

func TestOnlyAnAccountOfTheServiceIsCalled(t *testing.T) {
	for _, domain := range []string{
		"", "example.com", "amocrm.ru", "example.amocrm.ru.example.com", "example.amocrm.ru/path",
		"example.amocrm.ru:8443", "user@example.amocrm.ru", "https://example.amocrm.ru", "a.b.amocrm.ru",
	} {
		each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
			report := check(t, executor, map[string]string{"domain": domain, "accessToken": "example-access-token"})
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(c.sent) != 0 {
				t.Errorf("%q: %v", domain, report)
			}
		})
	}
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
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func contacts(next bool, rows ...string) reply {
	links := `{}`
	if next {
		links = `{"next":{"href":"https://example.amocrm.ru/api/v4/contacts?page=2"}}`
	}
	return ok(`{"_links":` + links + `,"_embedded":{"contacts":[` + strings.Join(rows, ",") + `]}}`)
}

func changedAt(id, at int) string {
	return fmt.Sprintf(`{"id":%d,"account_id":42,"updated_at":%d}`, id, at)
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
		if query.Has("order[updated_at]") {
			return cmp.Or(cmp.Compare(x.at, y.at), cmp.Compare(x.id, y.id))
		}
		return cmp.Compare(x.id, y.id)
	})
	limit, page := number("limit"), number("page")
	start := min((page-1)*limit, len(found))
	end := min(start+limit, len(found))
	if start == end {
		return reply{204, ""}
	}
	var rows []string
	for _, e := range found[start:end] {
		rows = append(rows, changedAt(e.id, e.at))
	}
	return contacts(end < len(found), rows...)
}

func TestContactsAreReadWithTheirFields(t *testing.T) {
	each(t, map[string]reply{"GET /api/v4/contacts": contacts(false,
		`{"id":7,"account_id":42,"name":"Ada Lovelace","first_name":"Ada","last_name":"Lovelace","responsible_user_id":3,"updated_at":100,
		 "_embedded":{"tags":[{"id":1,"name":"Hot"},{"id":2,"name":"VIP"}]},"custom_fields_values":[
		 {"field_id":1,"field_name":"Телефон","field_code":"PHONE","values":[{"value":"ext. 12"},{"value":"+44 20 7946 0958"}]},
		 {"field_id":2,"field_name":"Email","field_code":"EMAIL","values":[{"value":"ada@example.com","enum_code":"WORK"}]},
		 {"field_id":3,"field_name":"Position","field_code":"POSITION","values":[{"value":"Engineer"}]},
		 {"field_id":4,"field_name":"Бюджет","values":[{"value":1200.5}]},
		 {"field_id":5,"field_name":"Topics","values":[{"value":"News"},{"value":"Offers"}]},
		 {"field_id":6,"field_name":"Agreed","values":[{"value":true}]},
		 {"field_id":7,"field_name":"Scan","values":[{"value":{"file_uuid":"x"}}]},
		 {"field_id":8,"field_name":"Born","field_type":"birthday","values":[{"value":689115600}]},
		 {"field_id":9,"field_name":"Since","field_type":"date","values":[{"value":689115600}]},
		 {"field_id":10,"field_name":"Call at","field_type":"date_time","values":[{"value":689115600}]}]}`,
		`{"id":8,"account_id":42,"name":"Grace","updated_at":101,
		 "custom_fields_values":[{"field_id":1,"field_name":"Телефон","field_code":"PHONE","values":[{"value":"8 (900) 000-00-00"}]}]}`, `{"id":9,"account_id":42,"name":"Call +7 000","updated_at":101}`,
		`{"id":10,"account_id":42,"is_deleted":true,"updated_at":102}`)},
		func(t *testing.T, executor integrations.Executor, c *crm) {
			page := read(t, executor, "", nil)
			if !page.GetComplete() || len(page.GetOperations()) != 3 {
				t.Fatalf("page = %v", page)
			}
			person := page.GetOperations()[0].GetCustomer()
			if person.GetExternalId() != "7" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
				person.GetFirstName() != "Ada" || person.GetLastName() != "Lovelace" || person.GetEmailSubscription() != nil {
				t.Errorf("person = %v", person)
			}
			if phone := page.GetOperations()[1].GetCustomer().GetPhone(); phone != "+79000000000" {
				t.Errorf("phone typed without its plus = %q", phone)
			}
			got := map[string]any{}
			for name, value := range person.GetProperties() {
				got[name] = value.AsInterface()
			}
			want := map[string]any{"custom.owner_id": "3", "custom.labels": "Hot, VIP", "custom.position_3": "Engineer",
				"custom.field_4": 1200.5, "custom.topics_5": "News, Offers", "custom.agreed_6": true}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("properties = %v, want %v", got, want)
			}
			if a, b := page.GetOperations()[1].GetCustomer().GetFirstName(), page.GetOperations()[2].GetCustomer().GetFirstName(); a != "Grace" || b != "" {
				t.Errorf("names %q and %q", a, b)
			}
			query := c.queries["GET /api/v4/contacts"]
			if query.Get("order[id]") != "asc" || query.Get("limit") != "100" || query.Has("filter[updated_at][from]") ||
				!slices.Equal(c.sent, []string{"GET /api/v4/contacts"}) {
				t.Errorf("query = %v after %v", query, c.sent)
			}
		})
}

// drain reads the stream to its end, changing the account after a page, and tells which contacts came.
func drain(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, change func(page int)) map[string]bool {
	t.Helper()
	seen, checkpoint := map[string]bool{}, ""
	for number := 1; number <= 100; number++ {
		page := read(t, executor, checkpoint, window)
		if page.GetIssue().GetKind() != 0 || len(page.GetOperations()) > 100 {
			t.Fatalf("page %d: %v, %d operations", number, page.GetIssue().GetKind(), len(page.GetOperations()))
		}
		for _, operation := range page.GetOperations() {
			seen[operation.GetCustomer().GetExternalId()] = true
		}
		if page.GetComplete() {
			return seen
		}
		checkpoint = string(page.GetCheckpoint())
		if change != nil {
			change(number)
		}
	}
	t.Fatalf("no end after %d contacts, at %s", len(seen), checkpoint)
	return nil
}

func TestNoContactIsPassedOver(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:16:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"}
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
		"changes at the start":        {window, func() *book { return contactsOf(350, func(int) int { return 999 }) }, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				c.book = test.account()
				// A window that starts at the changes keeps the second before it too.
				if name == "changes at the start" {
					for i := range c.book.entries {
						c.book.entries[i].at = 1000
					}
				}
				seen := drain(t, executor, test.window, func(page int) {
					if page == test.after {
						c.book.drop(test.drop...)
					}
				})
				for _, e := range c.book.entries {
					if !seen[strconv.Itoa(e.id)] {
						t.Errorf("contact %d was passed over", e.id)
						break
					}
				}
				for _, query := range c.book.asked {
					filtered := query.Has("filter[updated_at][from]") || query.Has("filter[updated_at][to]")
					if filtered != (test.window != nil) {
						t.Fatalf("query = %v", query)
					}
				}
			})
		})
	}
}

func TestAnImportIsRefused(t *testing.T) {
	each(t, map[string]reply{"GET /api/v4/contacts": {429, `{}`}}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		if issue := read(t, executor, "", nil).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Errorf("issue = %v", issue)
		}
	})
	each(t, map[string]reply{"GET /api/v4/contacts": contacts(false, changedAt(1, 5))}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		other, err := executor.ReadImportPage(t.Context(), request("43", "", nil))
		if err != nil || other.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(other.GetOperations()) != 0 {
			t.Errorf("another account: %v, %v", other, err)
		}
	})
	each(t, map[string]reply{"GET /api/v4/contacts": {204, ""}}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		if page := read(t, executor, "", nil); !page.GetComplete() || page.GetIssue().GetKind() != 0 {
			t.Errorf("an empty account: %v", page)
		}
	})
	// Without the filtering add-on the changes cannot be read, and the read does not go round.
	each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
		c.book = contactsOf(250, func(id int) int { return id })
		c.book.noFilter = true
		window := &v1.ImportReadWindow{UpdatedFrom: "1970-01-01T00:01:40Z", UpdatedUntil: "1970-01-01T00:33:20Z"}
		if page := read(t, executor, "", window); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || page.GetComplete() {
			t.Errorf("page = %v", page.GetIssue().GetKind())
		}
	})
	for _, body := range []string{
		`{"_embedded":{"contacts":[{"id":2,"account_id":42},{"id":1,"account_id":42}]}}`, `{"_embedded":{"contacts":[{"id":1}]}}`,
	} {
		each(t, map[string]reply{"GET /api/v4/contacts": ok(body)}, func(t *testing.T, executor integrations.Executor, _ *crm) {
			if _, err := executor.ReadImportPage(t.Context(), request("42", "", nil)); err == nil {
				t.Errorf("%s was accepted", body)
			}
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, token string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: "42", Access: integrations.ByCredentials(credentials)}, TopicId: "deals", Url: "https://example.com/hook",
		Active: active, VerificationSettings: map[string]string{"webhookToken": token},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestDealSubscription(t *testing.T) {
	const list, create, remove = "GET /api/v4/webhooks", "POST /api/v4/webhooks", "DELETE /api/v4/webhooks"
	hook := func(address string, disabled bool) string {
		return fmt.Sprintf(`{"destination":%q,"disabled":%t,"settings":["add_lead","status_lead"]}`, address, disabled)
	}
	wanted := "https://example.com/hook?token=" + secret
	for name, test := range map[string]struct {
		hooks  []string
		active bool
		want   []string
	}{
		"created":                         {[]string{hook("https://example.com/other", false)}, true, []string{list, create}},
		"kept":                            {[]string{hook(wanted, false)}, true, []string{list}},
		"replaced token":                  {[]string{hook("https://example.com/hook?token=old", false)}, true, []string{list, create, remove}},
		"turned off":                      {[]string{hook(wanted, true)}, true, []string{list, remove, create}},
		"removed":                         {[]string{hook(wanted, false), hook("https://example.com/other", false)}, false, []string{list, remove}},
		"nothing to remove":               {nil, false, []string{list}},
		"written another way":             {[]string{hook("https://EXAMPLE.com:443/hook/?token="+secret, false)}, true, []string{list}},
		"turned off, written another way": {[]string{hook("https://EXAMPLE.com:443/hook?token="+secret, true)}, true, []string{list, remove, create}},
		"removed, written another way":    {[]string{hook("https://EXAMPLE.com:443/hook?token=old", false)}, false, []string{list, remove}},
		"without the events":              {[]string{fmt.Sprintf(`{"destination":%q,"settings":["add_lead"]}`, wanted)}, true, []string{list, remove, create}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{
				list: ok(fmt.Sprintf(`{"_total_items":%d,"_embedded":{"webhooks":[`, len(test.hooks)) + strings.Join(test.hooks, ",") + `]}}`), create: {201, `{}`}, remove: {204, ""},
			}, func(t *testing.T, executor integrations.Executor, c *crm) {
				response := subscribe(t, executor, test.active, secret)
				sent := slices.DeleteFunc(slices.Clone(c.sent), func(call string) bool { return call == "GET /api/v4/account" })
				if response.GetIssue().GetKind() != 0 || !slices.Equal(sent, test.want) {
					t.Errorf("issue %v after %v, want %v", response.GetIssue().GetKind(), sent, test.want)
				}
				// A webhook that is started anew keeps its destination as the account wrote it.
				posted := wanted
				if name == "turned off, written another way" {
					posted = "https://EXAMPLE.com:443/hook?token=" + secret
				}
				if slices.Contains(sent, create) && !slices.ContainsFunc(c.bodies, func(body string) bool {
					return body == `{"destination":"`+posted+`","settings":["add_lead","status_lead"]}`
				}) {
					t.Errorf("bodies = %v", c.bodies)
				}
			})
		})
	}
}

func TestAListWithoutSomeOfItsWebhooksIsAnIssue(t *testing.T) {
	list := ok(`{"_total_items":2,"_embedded":{"webhooks":[{"destination":"https://example.com/hook?token=old","settings":[]}]}}`)
	for active, sent := range map[bool]string{true: "GET /api/v4/webhooks", false: "DELETE /api/v4/webhooks"} {
		each(t, map[string]reply{"GET /api/v4/webhooks": list, "DELETE /api/v4/webhooks": {204, ""}},
			func(t *testing.T, executor integrations.Executor, c *crm) {
				response := subscribe(t, executor, active, secret)
				if response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || c.sent[len(c.sent)-1] != sent {
					t.Errorf("response = %v after %v", response, c.sent)
				}
			})
	}
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	each(t, map[string]reply{"GET /api/v4/webhooks": {204, ""}, "POST /api/v4/webhooks": {403, `{}`}},
		func(t *testing.T, executor integrations.Executor, _ *crm) {
			response := subscribe(t, executor, true, secret)
			if response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || len(response.GetVerificationSettings()) != 0 {
				t.Errorf("response = %v", response)
			}
		})
}

// lostWrite stops the call's context while the webhook is being created, as a timeout does.
type lostWrite struct {
	crm  *crm
	stop context.CancelFunc
}

func (l lostWrite) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		l.stop()
		return nil, req.Context().Err()
	}
	return l.crm.RoundTrip(req)
}

func TestATimedOutSubscriptionIsUnavailable(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	transport := lostWrite{&crm{replies: map[string]reply{"GET /api/v4/webhooks": {204, ""}}}, stop}
	response, err := amocrm.New(&http.Client{Transport: transport}).Topics.SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: "42", Access: integrations.ByCredentials(credentials)}, TopicId: "deals",
		Url: "https://example.com/hook", Active: true,
		VerificationSettings: map[string]string{"webhookToken": secret},
	})
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE ||
		len(response.GetVerificationSettings()) != 0 {
		t.Errorf("response = %v, %v", response, err)
	}
}

func callback(token string, form url.Values) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion}, Method: http.MethodPost,
		Url: "https://example.com/hook?token=" + token, Body: []byte(form.Encode()), Settings: map[string]string{"webhookToken": secret},
		Headers: []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}},
	}
}

func deliver(t *testing.T, executor integrations.Executor, token string, form url.Values) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), callback(token, form))
	if err != nil {
		t.Fatal(err)
	}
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
	verified := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	for name, test := range map[string]struct {
		token   string
		form    url.Values
		outcome v1.CallbackOutcome
		kinds   []string
	}{
		"added": {secret, added, verified, []string{"created"}},
		"moved": {secret, moved, verified, []string{"status"}},
		"two deals": {secret, url.Values{
			"leads[status][0][id]": {"12"}, "leads[status][0][status_id]": {"5"}, "leads[status][0][pipeline_id]": {"2"}, "leads[status][0][last_modified]": {"1"},
			"leads[status][1][id]": {"13"}, "leads[status][1][status_id]": {"5"}, "leads[status][1][pipeline_id]": {"2"}, "leads[status][1][last_modified]": {"1"},
		}, verified, []string{"status", "status"}},
		"a move to nowhere": {secret, url.Values{"leads[status][0][id]": {"12"}}, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, nil},
		"a contact":         {secret, url.Values{"contacts[add][0][id]": {"12"}}, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, nil},
		"a wrong token":     {"guess", added, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, nil},
		"not an id":         {secret, url.Values{"leads[add][0][id]": {"x"}}, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, nil},
		"empty":             {secret, url.Values{}, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, c *crm) {
				response := deliver(t, executor, test.token, test.form)
				var kinds []string
				for _, reference := range response.GetBusinessEvents().GetNotificationReferences() {
					kinds = append(kinds, reference.GetKind())
					if strings.Contains(reference.String(), "Secret plan") {
						t.Errorf("reference = %v", reference)
					}
				}
				if response.GetOutcome() != test.outcome || !slices.Equal(kinds, test.kinds) || len(c.sent) != 0 {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, form url.Values) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, secret, form).GetBusinessEvents().GetNotificationReferences()[0]
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: amocrm.SettingsVersion, Id: "42", Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func leadRecord(status int, people string) reply {
	closed := "null"
	if status == 142 || status == 143 {
		closed = "1900"
	}
	return ok(fmt.Sprintf(`{"id":12,"name":"Secret plan","price":300,"status_id":%d,"pipeline_id":2,"created_at":1000,"updated_at":2000,
		"closed_at":%s,"_embedded":{"contacts":[%s]}}`, status, closed, people))
}

const (
	leadPath, contactPath = "GET /api/v4/leads/12", "GET /api/v4/contacts/7"
	pipelinePath          = "GET /api/v4/leads/pipelines/2"
	people                = `{"id":8,"is_main":false},{"id":7,"is_main":true}`
)

var person = ok(`{"id":7,"name":"Ada","custom_fields_values":[{"field_id":2,"field_code":"EMAIL","values":[{"value":"ada@example.com"}]}]}`)

func TestADealEventIsAboutItsMainContact(t *testing.T) {
	for name, test := range map[string]struct {
		form   url.Values
		status int
		action string
		stage  string
		at     int64
	}{
		"added":          {added, 5, "Deal Created", "Contract", 1000},
		"added as won":   {added, 142, "Deal Created", "Won", 1000},
		"stage":          {moved, 5, "Deal Stage Changed", "Contract", 100},
		"won":            {movedTo(142, 1500), 142, "Deal Won", "Won", 1500},
		"lost":           {movedTo(143, 1500), 143, "Deal Lost", "", 1500},
		"unknown status": {movedTo(6, 100), 6, "Deal Stage Changed", "", 100},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{
				leadPath: leadRecord(test.status, people), contactPath: person,
				pipelinePath: ok(`{"id":2,"name":"Sales","_embedded":{"statuses":[{"id":5,"name":"Contract"},{"id":142,"name":"Won"}]}}`),
			}, func(t *testing.T, executor integrations.Executor, c *crm) {
				items := resolve(t, executor, test.form).GetOperations().GetItems()
				if len(items) != 2 || items[0].GetUserId() != "" || items[1].GetTrack().GetAction() != test.action {
					t.Fatalf("items = %v", items)
				}
				var traits, properties map[string]any
				_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
				_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
				want := map[string]any{"currency": "RUB", "dealId": "12", "pipeline": "Sales", "value": 300}
				if test.stage != "" {
					want["stage"] = test.stage
				}
				if items[1].GetOccurredAt().GetSeconds() != test.at {
					t.Errorf("occurred at %v", items[1].GetOccurredAt())
				}
				if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada]" || fmt.Sprint(properties) != fmt.Sprint(want) {
					t.Errorf("traits %v, properties %v", traits, properties)
				}
				if c.queries[leadPath].Get("with") != "contacts" {
					t.Errorf("query = %v", c.queries[leadPath])
				}
			})
		})
	}
}

// The deal is read after both moves were made: only the later one is recorded, and once.
func TestTwoQuickMoves(t *testing.T) {
	each(t, map[string]reply{
		leadPath: leadRecord(142, people), contactPath: person, pipelinePath: ok(`{"id":2,"name":"Sales"}`),
	}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		first := resolve(t, executor, movedTo(5, 100)).GetOperations().GetItems()
		if len(first) != 1 || first[0].GetIgnore() == nil {
			t.Errorf("the move that was left = %v", first)
		}
		second := resolve(t, executor, movedTo(142, 101)).GetOperations().GetItems()
		if len(second) != 2 || second[1].GetTrack().GetAction() != "Deal Won" || second[1].GetMessageId() != "12:won:101" {
			t.Errorf("the later move = %v", second)
		}
	})
}

func TestADealThatCannotBeRead(t *testing.T) {
	ignored := func(reason v1.NotificationIgnoreReason) func(*v1.ResolveNotificationResponse) bool {
		return func(r *v1.ResolveNotificationResponse) bool { return r.GetIgnored() == reason }
	}
	skipped := func(r *v1.ResolveNotificationResponse) bool {
		return len(r.GetOperations().GetItems()) == 1 && r.GetOperations().GetItems()[0].GetIgnore() != nil
	}
	waits := func(issue v1.IssueKind) func(*v1.ResolveNotificationResponse) bool {
		return func(r *v1.ResolveNotificationResponse) bool {
			return r.GetIssue().GetKind() == issue && r.GetResult() == nil
		}
	}
	for name, test := range map[string]struct {
		replies map[string]reply
		check   func(*v1.ResolveNotificationResponse) bool
	}{
		"gone":         {map[string]reply{leadPath: {204, ""}}, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)},
		"out of sight": {map[string]reply{leadPath: {403, `{}`}}, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED)},
		"blocked": {map[string]reply{"GET /api/v4/account": {403, `{}`}, leadPath: {403, `{}`}},
			waits(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"too fast":   {map[string]reply{leadPath: {429, `{}`}}, waits(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"no contact": {map[string]reply{leadPath: leadRecord(5, "")}, skipped},
		"no email":   {map[string]reply{leadPath: leadRecord(5, people), contactPath: ok(`{"id":7}`)}, skipped},
		"names fail": {map[string]reply{leadPath: leadRecord(5, people), contactPath: person, pipelinePath: {500, ``}},
			waits(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, _ *crm) {
				if response := resolve(t, executor, moved); !test.check(response) {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	c := &crm{replies: map[string]reply{"GET /api/v4/contacts": {204, ""}, "GET /api/v4/webhooks": {204, ""}}}
	if err := registry.Register(amocrm.New(&http.Client{Transport: c})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, amocrm.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: amocrm.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != "42" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsList(t *testing.T) {
	each(t, map[string]reply{"GET /api/v4/contacts": ok(`{"_links":{}}`)}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		page := read(t, executor, "", nil)
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
			t.Errorf("page = %v", page)
		}
	})
	each(t, map[string]reply{"GET /api/v4/contacts": contacts(false)}, func(t *testing.T, executor integrations.Executor, _ *crm) {
		if page := read(t, executor, "", nil); page.GetIssue() != nil || !page.GetComplete() {
			t.Errorf("an empty list: %v", page)
		}
	})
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
		contacts := people
		if history.Nobody {
			contacts = ""
		}
		return integrationstest.DealReport{
			Provider: amocrm.New(&http.Client{Transport: &crm{replies: map[string]reply{
				"GET /api/v4/account": ok(fmt.Sprintf(`{"id":42,"currency":%q}`, history.Currency)),
				leadPath: ok(fmt.Sprintf(`{"id":12,"price":%s,"status_id":%d,"pipeline_id":%d,"created_at":1000,"_embedded":{"contacts":[%s]}}`,
					cmp.Or(history.Amount, "0"), status(last.Won), pipeline(last), contacts)),
				contactPath: person, pipelinePath: ok(`{"id":2,"name":"Sales"}`),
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
	for name, test := range map[string]struct {
		form   url.Values
		status int
		action string
		won    int64
		left   int64
	}{
		"added as won": {addedAsWon, 142, "Deal Created", 1000, 0},
		"lost":         {movedFrom(142, 143, 1500), 143, "Deal Lost", 0, 1500},
		// The stage has the same id in every pipeline.
		"won in another pipeline":        {movedFrom(142, 142, 1500), 142, "Deal Stage Changed", 0, 0},
		"left, and moved on before read": {movedFrom(142, 5, 1500), 6, "Deal Stage Changed", 0, 1500},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{leadPath: leadRecord(test.status, people), contactPath: person, pipelinePath: ok(`{"id":2,"name":"Sales"}`)},
				func(t *testing.T, executor integrations.Executor, _ *crm) {
					items := resolve(t, executor, test.form).GetOperations().GetItems()
					if len(items) != 2 {
						t.Fatalf("items = %v", items)
					}
					track := items[1].GetTrack()
					if track.GetAction() != test.action || track.GetDealWon().GetWonAt().GetSeconds() != test.won ||
						track.GetDealLeftWon().GetLeftAt().GetSeconds() != test.left {
						t.Errorf("track = %v", track)
					}
				})
		})
	}
}
