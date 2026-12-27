package magento_test

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/magento"
	"google.golang.org/protobuf/proto"
)

//go:embed testdata/order.json
var sampleOrder string

var credentials = map[string]string{
	"storeUrl": "https://example.com/shop", "consumerKey": "example-consumer", "consumerSecret": "example-consumer-secret",
	"accessToken": "example-token", "accessTokenSecret": "example-token-secret",
}

var (
	oauthPair = regexp.MustCompile(`(oauth_[a-z_]+)="([^"]*)"`)
	bracket   = regexp.MustCompile(`\[value\]$`)
)

// signed checks a request's signature as Magento computes it: the OAuth parameters and the query are
// encoded once, the whole request's bracketed values once more, and the result is signed with
// HMAC-SHA256.
func signed(req *http.Request) bool {
	params := map[string]string{}
	for _, pair := range oauthPair.FindAllStringSubmatch(req.Header.Get("Authorization"), -1) {
		params[pair[1]], _ = url.PathUnescape(pair[2])
	}
	signature := params["oauth_signature"]
	delete(params, "oauth_signature")
	if params["oauth_consumer_key"] != "example-consumer" || params["oauth_token"] != "example-token" ||
		params["oauth_signature_method"] != "HMAC-SHA256" || params["oauth_nonce"] == "" || params["oauth_timestamp"] == "" {
		return false
	}
	for name, values := range req.URL.Query() {
		value := values[0]
		if bracket.MatchString(name) {
			value = url.QueryEscape(value)
		}
		params[name] = value
	}
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	slices.Sort(names)
	pairs := make([]string, len(names))
	for i, name := range names {
		pairs[i] = url.QueryEscape(name) + "=" + url.QueryEscape(params[name])
	}
	base := req.Method + "&" + url.QueryEscape("https://"+req.URL.Host+req.URL.Path) + "&" + url.QueryEscape(strings.Join(pairs, "&"))
	mac := hmac.New(sha256.New, []byte("example-consumer-secret&example-token-secret"))
	mac.Write([]byte(base))
	return signature == base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type reply struct {
	status  int
	body    string
	media   string
	failure error
}

// shop answers a signed request and keeps what it was asked.
type shop struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []url.Values
}

func (s *shop) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "example.com" || !signed(req) {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, strings.TrimPrefix(req.URL.Path, "/shop/rest/V1"))
	s.queries = append(s.queries, req.URL.Query())
	r := s.answer(req)
	if r.failure != nil {
		return nil, r.failure
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.media == "" {
		r.media = "application/json; charset=utf-8"
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Content-Type": {r.media}, "Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

const empty = `{"items":[],"total_count":0}`

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

func list(total int, rows ...string) reply {
	return reply{body: `{"items":[` + strings.Join(rows, ",") + `],"total_count":` + strconv.Itoa(total) + `}`}
}

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *shop)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &shop{answer: answer}
			registry := integrations.NewRegistry()
			if err := registry.Register(magento.New(&http.Client{Transport: s})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: magento.ID, SettingsVersion: 1, Credentials: credentials,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: magento.ID, SettingsVersion: 1, AccountId: "example.com/shop", StreamId: stream, SyncMode: mode,
		Credentials: credentials, Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestOneStoreTypedTwoWaysIsOneAccount(t *testing.T) {
	each(t, fixed(reply{body: empty}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		with := func(typed string) map[string]string {
			values := map[string]string{}
			for k, v := range credentials {
				values[k] = v
			}
			values["storeUrl"] = typed
			return values
		}
		for _, typed := range []string{"example.com/shop", " HTTPS://Example.COM.:443/shop/ ", "https://example.com/shop/admin/dashboard", "https://example.com/shop/rest/V1"} {
			if report := check(t, executor, with(typed)); report.GetAccountId() != "example.com/shop" || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("%q: %v", typed, report)
			}
		}
		for _, typed := range []string{"", "http://example.com", "https://user@example.com", "https://example.com:8443", "https://localhost", "https://[::1]"} {
			if report := check(t, executor, with(typed)); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || report.GetAccountId() != "" {
				t.Errorf("%q: %v", typed, report)
			}
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused keys":     {reply{status: 401, body: `{"message":"The signature is invalid."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"not given":        {reply{status: 401, body: `{"message":"The consumer isn't authorized to access %resources."}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"forbidden":        {reply{status: 403, body: `{}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no API there":     {reply{status: 404, body: `{}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":         {reply{status: 301}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":        {reply{status: 429, body: `slow down`, media: "text/plain"}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"token cut short":  {reply{status: 400, body: `{"message":"The token length is invalid. Check the length and try again."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"clock set wrong":  {reply{status: 400, body: `{"message":"Incorrect timestamp value in the oauth_timestamp parameter"}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"server error":     {reply{status: 500, body: `{}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"maintenance page": {reply{body: `<html>Back soon</html>`, media: "text/html"}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"broken JSON":      {reply{body: `<br />{}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"too large":        {reply{body: `[` + strings.Repeat(" ", 16<<20) + `]`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"no answer":        {reply{failure: io.ErrUnexpectedEOF}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, s *shop) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" {
					t.Errorf("report = %v after %v", report, s.calls)
				}
				for _, stream := range []string{"customers", "orders"} {
					page := read(t, executor, stream, "", &v1.ImportReadWindow{UpdatedFrom: "2026-01-01T00:00:00Z", UpdatedUntil: "2026-02-01T00:00:00Z"})
					if page.GetIssue().GetKind() != test.want || page.GetComplete() || len(page.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, page)
					}
				}
			})
		})
	}
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	each(t, func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/creditmemos") {
			return reply{status: 401, body: `{"message":"The consumer isn't authorized to access %resources."}`}
		}
		return reply{body: empty}
	}, func(t *testing.T, executor integrations.Executor, _ *shop) {
		report := check(t, executor, credentials)
		streams := report.GetImportStreams()
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(streams) != 2 ||
			streams[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE || streams[1].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("report = %v", report)
		}
	})
}

func TestTheDefaultClientRefusesAPrivateAddress(t *testing.T) {
	reached := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer server.Close()
	registry := integrations.NewRegistry()
	if err := registry.Register(magento.New(nil)); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		values := map[string]string{}
		for k, v := range credentials {
			values[k] = v
		}
		values["storeUrl"] = host
		report := check(t, registry, values)
		if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || reached {
			t.Errorf("%s: %v", host, report)
		}
	}
}

func customer(id int, subscribed bool) string {
	n := strconv.Itoa(id)
	return `{"id":` + n + `,"email":"c` + n + `@example.com","firstname":"Jane","lastname":"Doe","addresses":[{"telephone":"555"},` +
		`{"telephone":"+1 (555) 555-5555","default_billing":true}],"extension_attributes":{"is_subscribed":` + strconv.FormatBool(subscribed) + `}}`
}

// after is the entity id a search reads past.
func after(query url.Values) int {
	for name, values := range query {
		if strings.HasSuffix(name, "[field]") && values[0] == "entity_id" && strings.Contains(name, "filterGroups") {
			id, _ := strconv.Atoi(query.Get(strings.TrimSuffix(name, "[field]") + "[value]"))
			return id
		}
	}
	return 0
}

func TestCustomersArePagedByID(t *testing.T) {
	answer := func(req *http.Request) reply {
		from := after(req.URL.Query())
		var rows []string
		for id := from + 1; id <= 120 && len(rows) < 50; id++ {
			rows = append(rows, customer(id, id == 1))
		}
		return list(120-from, rows...)
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *shop) {
		var total, subscribed int
		var checkpoint string
		for i := 0; ; i++ {
			page := read(t, executor, "customers", checkpoint, nil)
			if page.GetIssue().GetKind() != 0 || i > 5 {
				t.Fatalf("page %d = %v", i, page)
			}
			for _, operation := range page.GetOperations() {
				c := operation.GetCustomer()
				total++
				if c.GetPhone() != "+15555555555" || c.GetFirstName() != "Jane" {
					t.Fatalf("customer = %v", c)
				}
				if c.GetEmailSubscription() != nil {
					subscribed++
				}
			}
			if page.GetComplete() {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		if total != 120 || subscribed != 1 {
			t.Errorf("read %d customers, %d subscribed", total, subscribed)
		}
	})
}

func orderWith(replacements ...string) string {
	return strings.NewReplacer(replacements...).Replace(sampleOrder)
}

func orders(order, memos string) func(*http.Request) reply {
	return func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/creditmemos") {
			if memos == "" {
				return reply{body: empty}
			}
			return reply{body: memos}
		}
		return list(1, order)
	}
}

func assertSample(t *testing.T, order *v1.Order) {
	t.Helper()
	want := &v1.Order{
		ExternalId: "100", OccurredAt: "2026-01-10T21:05:30Z", UpdatedAt: "2026-01-12T08:00:00Z",
		Currency: "USD", Total: "36.39", Email: "jane@example.com",
		Lines: []*v1.OrderLine{{ProductId: "62", VariantId: "56", Name: "Hoodie", Sku: "MH01-XS-Black", Quantity: "1", UnitPrice: "31.39"}},
	}
	if !proto.Equal(order, want) {
		t.Errorf("order = %v", order)
	}
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

func TestPastAndChangedOrders(t *testing.T) {
	each(t, orders(sampleOrder, ""), func(t *testing.T, executor integrations.Executor, s *shop) {
		page := read(t, executor, "orders", "", past)
		if !page.GetComplete() || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		assertSample(t, page.GetOperations()[0].GetEvent().GetOrder())
		if got := s.queries[0]; got.Get("searchCriteria[filterGroups][0][filters][0][value]") != "20261201000000" || len(s.calls) != 1 {
			t.Errorf("query = %v, calls %v", got, s.calls)
		}
		read(t, executor, "orders", "90", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		query := s.queries[1]
		for group, want := range []string{"updated_at gteq 20261201100000", "updated_at lt 20261201110001", "entity_id gt 90"} {
			prefix := "searchCriteria[filterGroups][" + strconv.Itoa(group) + "][filters][0]"
			if got := query.Get(prefix+"[field]") + " " + query.Get(prefix+"[conditionType]") + " " + query.Get(prefix+"[value]"); got != want {
				t.Errorf("filter %d = %s", group, got)
			}
		}
		if page := read(t, executor, "orders", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("unbounded read = %v", page)
		}
	})
}

func TestWhichOrdersWerePaid(t *testing.T) {
	const paid = `"base_total_paid": 36.39,`
	for name, test := range map[string]struct {
		order string
		paid  bool
	}{
		"paid in full":               {sampleOrder, true},
		"not paid":                   {orderWith(paid, ""), false},
		"partly paid":                {orderWith(paid, `"base_total_paid": 10,`), false},
		"partly paid, canceled":      {orderWith(paid, `"base_total_paid": 10, "base_total_canceled": 26.39,`, `"state": "complete"`, `"state": "canceled"`), true},
		"partly invoiced, canceled":  {orderWith(paid, `"base_total_paid": 10, "base_total_canceled": 26.39,`), true},
		"canceled in part, owing":    {orderWith(paid, `"base_total_paid": 10, "base_total_canceled": 16.39,`), false},
		"nothing paid, all canceled": {orderWith(paid, `"base_total_paid": 0, "base_total_canceled": 36.39,`), false},
		"partly paid, returned":      {orderWith(paid, `"base_total_paid": 10, "base_total_refunded": 1,`), true},
		"canceled unpaid":            {orderWith(paid, "", `"state": "complete"`, `"state": "canceled"`), false},
		"created after the request":  {orderWith(`2026-01-10`, `2027-01-10`), false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, orders(test.order, ""), func(t *testing.T, executor integrations.Executor, _ *shop) {
				page := read(t, executor, "orders", "", past)
				if !page.GetComplete() || (len(page.GetOperations()) == 1) != test.paid {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestRefundsAndCancellation(t *testing.T) {
	order := orderWith(`"state": "complete"`, `"state": "canceled"`, `"base_total_paid": 36.39,`, `"base_total_paid": 36.39, "base_total_refunded": 12.5,`)
	memos := `{"items":[{"entity_id":3,"order_id":100,"state":2,"base_grand_total":10,"created_at":"2026-01-11 00:00:00"},` +
		`{"entity_id":4,"order_id":100,"state":3,"base_grand_total":9,"created_at":"2026-01-11 00:00:00"},` +
		`{"entity_id":5,"order_id":100,"state":2,"base_grand_total":2.5,"created_at":"2026-01-12 00:00:00"}],"total_count":3}`
	each(t, orders(order, memos), func(t *testing.T, executor integrations.Executor, s *shop) {
		got := read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder()
		if got.GetCancelledAt() != got.GetUpdatedAt() || len(got.GetRefunds()) != 2 ||
			!proto.Equal(got.GetRefunds()[0], &v1.OrderRefund{ExternalId: "3", OccurredAt: "2026-01-11T00:00:00Z", Total: "10"}) ||
			got.GetRefunds()[1].GetTotal() != "2.5" {
			t.Errorf("order = %v", got)
		}
		if s.queries[1].Get("searchCriteria[filterGroups][0][filters][0][value]") != "100" {
			t.Errorf("query = %v", s.queries[1])
		}
	})
}

func TestTheMoneyReceived(t *testing.T) {
	const paid = `"base_total_paid": 36.39,`
	for name, test := range map[string]struct{ order, total, quantity string }{
		"canceled in part": {orderWith(paid, `"base_total_paid": 10, "base_total_canceled": 26.39,`,
			`"qty_ordered": 1, "base_price": 29`, `"qty_ordered": 3, "qty_canceled": 2, "base_price": 29`), "10", "1"},
		"partly paid, returned":      {orderWith(paid, `"base_total_paid": 10, "base_total_refunded": 1,`), "10", "1"},
		"store credit and gift card": {orderWith(paid, paid+` "extension_attributes": {"base_customer_balance_amount": 5, "base_gift_cards_amount": 2},`), "43.39", "1"},
		"the same on the order":      {orderWith(paid, paid+` "base_customer_balance_amount": 5, "base_gift_cards_amount": 2,`), "43.39", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, orders(test.order, ""), func(t *testing.T, executor integrations.Executor, _ *shop) {
				order := read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder()
				if order.GetTotal() != test.total || order.GetLines()[0].GetQuantity() != test.quantity {
					t.Errorf("order = %v", order)
				}
			})
		})
	}
}

func TestCreditMemosAreReadTenOrdersAtATimeAndPaged(t *testing.T) {
	var rows []string
	for id := 101; id <= 112; id++ {
		rows = append(rows, orderWith(`"entity_id": 100`, `"entity_id": `+strconv.Itoa(id),
			`"base_total_paid": 36.39,`, `"base_total_paid": 36.39, "base_total_refunded": 2,`))
	}
	memo := func(id, order int) string {
		return `{"entity_id":` + strconv.Itoa(id) + `,"order_id":` + strconv.Itoa(order) +
			`,"state":2,"base_grand_total":1,"created_at":"2026-01-11 00:00:00","extension_attributes":{"base_gift_cards_amount":1}}`
	}
	answer := func(req *http.Request) reply {
		query := req.URL.Query()
		if !strings.HasSuffix(req.URL.Path, "/creditmemos") {
			return list(len(rows), rows...)
		}
		first, _ := strconv.Atoi(query.Get("searchCriteria[filterGroups][0][filters][0][value]"))
		if from := after(query); from != 0 {
			return list(1, memo(from+1000, first))
		}
		return list(2, memo(first, first))
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *shop) {
		operations := read(t, executor, "orders", "", past).GetOperations()
		refunds := operations[0].GetEvent().GetOrder().GetRefunds()
		if len(operations) != 12 || len(refunds) != 2 || refunds[0].GetTotal() != "2" || len(s.queries) != 5 {
			t.Fatalf("refunds %v after %d requests", refunds, len(s.queries))
		}
		for _, query := range s.queries {
			if query.Get("searchCriteria[sortOrders][0][field]") != "entity_id" || query.Get("searchCriteria[sortOrders][0][direction]") != "ASC" {
				t.Errorf("unsorted: %v", query)
			}
			if query.Has("searchCriteria[filterGroups][0][filters][10][value]") {
				t.Errorf("more than ten ids: %v", query)
			}
		}
	})
}

func TestRowsOutOfOrderFailThePage(t *testing.T) {
	second := orderWith(`"entity_id": 100`, `"entity_id": 99`)
	refunded := orderWith(`"base_total_paid": 36.39,`, `"base_total_paid": 36.39, "base_total_refunded": 1,`)
	const memos = `{"items":[{"entity_id":5,"order_id":100},{"entity_id":4,"order_id":100}],"total_count":2}`
	for name, answer := range map[string]func(*http.Request) reply{
		"orders":       func(*http.Request) reply { return list(2, sampleOrder, second) },
		"credit memos": orders(refunded, memos),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answer, func(t *testing.T, executor integrations.Executor, _ *shop) {
				page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
					ProviderId: magento.ID, SettingsVersion: 1, AccountId: "example.com/shop", StreamId: "orders", SyncMode: "backfill",
					Credentials: credentials, Window: past,
				})
				if err == nil {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsSkipped(t *testing.T) {
	each(t, orders(orderWith(`"base_currency_code": "USD"`, `"base_currency_code": "points"`), ""), func(t *testing.T, executor integrations.Executor, _ *shop) {
		skipped := read(t, executor, "orders", "", past).GetOperations()[0].GetSkipped()
		if skipped.GetExternalId() != "100" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE {
			t.Errorf("skipped = %v", skipped)
		}
	})
}

func TestTheRequestDoesNotFollowARedirect(t *testing.T) {
	each(t, fixed(reply{status: 302}), func(t *testing.T, executor integrations.Executor, s *shop) {
		read(t, executor, "orders", "", past)
		if len(s.calls) != 1 {
			t.Errorf("calls = %v", s.calls)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(magento.New(&http.Client{Transport: &shop{answer: fixed(reply{body: empty})}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, magento.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: magento.ID, SettingsVersion: version, Credentials: example.Account,
			})
			if err != nil || report.GetAccountId() != "example.com/shop" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
