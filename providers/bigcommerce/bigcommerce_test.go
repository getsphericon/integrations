package bigcommerce_test

import (
	_ "embed"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bigcommerce"
	"google.golang.org/protobuf/proto"
)

var (
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/products.json
	sampleLines string
	//go:embed testdata/webhook.json
	sampleWebhook string
)

const (
	secret  = "a-long-webhook-secret"
	address = "https://example.com/hook"
)

var credentials = map[string]string{"storeHash": "abc123", "accessToken": "example-token"}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers "METHOD /path" below the store and keeps what it was asked.
type api struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []string
	bodies  []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.bigcommerce.com" || !strings.HasPrefix(req.URL.Path, "/stores/abc123/") ||
		req.Header.Get("X-Auth-Token") != "example-token" || req.Header.Get("Accept") != "application/json" {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/stores/abc123"))
	s.queries = append(s.queries, req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	r := s.answer(req)
	if r.failure != nil {
		return nil, r.failure
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			if err := registry.Register(bigcommerce.New(&http.Client{Transport: s})); err != nil {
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
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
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
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// emptyStore answers the check of a store that holds nothing.
func emptyStore(req *http.Request) reply {
	if strings.HasSuffix(req.URL.Path, "/v3/customers") {
		return reply{body: `{"data":[],"meta":{}}`}
	}
	return reply{body: `[]`}
}

func TestTheStoreHashIsTheAccount(t *testing.T) {
	each(t, emptyStore, func(t *testing.T, executor integrations.Executor, _ *api) {
		for _, typed := range []string{"abc123", " https://api.bigcommerce.com/stores/abc123/v3/ "} {
			report := check(t, executor, map[string]string{"storeHash": typed, "accessToken": "example-token"})
			if report.GetAccountId() != "abc123" || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("%q: %v", typed, report)
			}
		}
		for _, typed := range []string{"", "abc/../def", "example.com"} {
			report := check(t, executor, map[string]string{"storeHash": typed, "accessToken": "example-token"})
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || report.GetAccountId() != "" {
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
		"refused token": {reply{status: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"unknown store": {reply{status: 404}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, s *api) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" {
					t.Errorf("report = %v after %v", report, s.calls)
				}
				for _, stream := range []string{"customers", "orders"} {
					page := read(t, executor, stream, "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"})
					if page.GetIssue().GetKind() != test.want || page.GetComplete() || len(page.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, page)
					}
				}
			})
		})
	}
}

func TestAStreamWithoutScopeIsNamed(t *testing.T) {
	each(t, func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/customers") {
			return reply{status: 403}
		}
		return reply{status: 204}
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, credentials)
		streams := report.GetImportStreams()
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(streams) != 2 ||
			streams[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || streams[1].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("report = %v", report)
		}
	})
}

func customers(from, to int) string {
	var rows []string
	for id := from; id <= to; id++ {
		n := strconv.Itoa(id)
		rows = append(rows, `{"id":`+n+`,"email":"c`+n+`@example.com","first_name":"Jane","last_name":"Doe","phone":"+1 (415) 555-0100","accepts_product_review_abandoned_cart_emails":true}`)
	}
	return `{"data":[` + strings.Join(rows, ",") + `],"meta":{"cursor_pagination":{"end_cursor":"after` + strconv.Itoa(to) + `"}}}`
}

func subscriber(id int, source, consents string) string {
	n := strconv.Itoa(id)
	return `{"id":` + n + `,"email":"s` + n + `@example.com","first_name":"","last_name":"","source":"` + source + `","consents":` + consents +
		`,"date_modified":"2026-12-01T10:00:00Z"}`
}

func TestCustomersThenStorefrontSubscribers(t *testing.T) {
	answer := func(req *http.Request) reply {
		query := req.URL.Query()
		if strings.HasSuffix(req.URL.Path, "/subscribers") {
			rows := map[string]string{
				"1": subscriber(1, "storefront", `["marketing_newsletter"]`) + "," + subscriber(2, "storefront", `[]`) + "," +
					subscriber(3, "order", `["marketing_newsletter"]`) + "," + subscriber(4, "custom", `["marketing_newsletter"]`),
				"2": subscriber(5, "storefront", `["marketing_newsletter"]`),
			}[query.Get("page")]
			if query.Get("source") != "storefront" {
				return reply{status: 500}
			}
			return reply{body: `{"data":[` + rows + `],"meta":{"pagination":{"total_pages":2}}}`}
		}
		if query.Get("after") == "after50" {
			return reply{body: customers(51, 52)}
		}
		return reply{body: customers(1, 50)}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		var emails, subscribed []string
		var checkpoint string
		for i := 0; ; i++ {
			page := read(t, executor, "customers", checkpoint, nil)
			if page.GetIssue().GetKind() != 0 || i > 8 {
				t.Fatalf("page %d = %v", i, page)
			}
			for _, operation := range page.GetOperations() {
				customer := operation.GetCustomer()
				emails = append(emails, customer.GetEmail())
				if customer.GetEmailSubscription().GetState() == v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED {
					subscribed = append(subscribed, customer.GetExternalId())
				} else if customer.GetEmailSubscription() != nil || customer.GetPhone() != "+14155550100" {
					t.Fatalf("customer = %v", customer)
				}
			}
			if page.GetComplete() {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		if len(emails) != 54 || strings.Join(subscribed, ",") != "subscriber-5,subscriber-1" {
			t.Errorf("read %d people, subscribed %v", len(emails), subscribed)
		}
	})
}

func TestCustomersChangedInAPeriod(t *testing.T) {
	each(t, fixed(reply{body: `{"data":[],"meta":{}}`}), func(t *testing.T, executor integrations.Executor, s *api) {
		read(t, executor, "customers", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		for _, part := range []string{"date_modified%3Amin=2026-12-01T09%3A59%3A59Z", "date_modified%3Amax=2026-12-01T11%3A00%3A01Z"} {
			if !strings.Contains(s.queries[0], part) {
				t.Errorf("query %s lacks %s", s.queries[0], part)
			}
		}
	})
}

func TestAPageWithoutItsList(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{"meta":{"pagination":{"total_pages":1}}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"data":[],"meta":{"pagination":{"total_pages":1}}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				for _, checkpoint := range []string{"", `{"s":true,"p":1}`} {
					page := read(t, executor, "customers", checkpoint, nil)
					done := page.GetComplete() || len(page.GetCheckpoint()) != 0
					if page.GetIssue().GetKind() != test.want || done == (test.want != v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
						t.Errorf("after %q: %v", checkpoint, page)
					}
				}
			})
		})
	}
}

func orderWith(replacements ...string) string {
	return strings.NewReplacer(replacements...).Replace(sampleOrder)
}

func shop(orders, refunds string) func(*http.Request) reply {
	return func(req *http.Request) reply {
		switch path := req.URL.Path; {
		case strings.HasSuffix(path, "/products"):
			return reply{body: sampleLines}
		case strings.HasSuffix(path, "/payment_actions/refunds"):
			return reply{body: `{"data":[` + refunds + `],"meta":{}}`}
		case strings.HasSuffix(path, "/v2/orders"):
			return reply{body: "[" + orders + "]"}
		default:
			return reply{body: orders}
		}
	}
}

func assertSample(t *testing.T, order *v1.Order) {
	t.Helper()
	want := &v1.Order{
		ExternalId: "100", OccurredAt: "2018-01-10T21:05:30Z", UpdatedAt: "2018-12-05T20:16:55Z",
		Currency: "USD", Total: "361.95", Email: "jane@example.com",
		Lines: []*v1.OrderLine{{ProductId: "20", VariantId: "99", Name: "Journal", Sku: "J-1", Quantity: "2", UnitPrice: "54"}},
	}
	if !proto.Equal(order, want) {
		t.Errorf("order = %v", order)
	}
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

func TestWhichOrdersWerePaid(t *testing.T) {
	const captured, completed = `"payment_status": "captured"`, `"status_id": 11`
	for name, test := range map[string]struct {
		order string
		paid  bool
	}{
		"captured":                  {sampleOrder, true},
		"only authorized":           {orderWith(captured, `"payment_status": "authorized"`), false},
		"incomplete":                {orderWith(completed, `"status_id": 0`), false},
		"declined":                  {orderWith(completed, `"status_id": 6`), false},
		"archived":                  {orderWith(`"is_deleted": false`, `"is_deleted": true`), false},
		"offline, awaiting":         {orderWith(captured, `"payment_status": ""`), false},
		"offline, refunded":         {orderWith(captured, `"payment_status": ""`, completed, `"status_id": 4`), true},
		"offline, partly refunded":  {orderWith(captured, `"payment_status": ""`, completed, `"status_id": 14`), true},
		"offline, completed":        {orderWith(captured, `"payment_status": ""`, completed, `"status_id": 10`), true},
		"completed, not yet paid":   {orderWith(captured, `"payment_status": "capture pending"`, completed, `"status_id": 10`), false},
		"created after the request": {orderWith(`2018 21:05:30`, `2027 21:05:30`), false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(test.order, ""), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				if !page.GetComplete() || (len(page.GetOperations()) == 1) != test.paid {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestAPastOrder(t *testing.T) {
	each(t, shop(sampleOrder, ""), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", past)
		if len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		assertSample(t, page.GetOperations()[0].GetEvent().GetOrder())
		if len(s.calls) != 2 {
			t.Errorf("an order without refunds asked for %v", s.calls)
		}
		read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"})
		for _, part := range []string{"min_date_modified=2026-12-01T09%3A59%3A59Z", "max_date_modified=2026-12-01T11%3A00%3A01Z"} {
			if !strings.Contains(s.queries[2], part) {
				t.Errorf("query %s lacks %s", s.queries[2], part)
			}
		}
		if page := read(t, executor, "orders", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("unbounded read = %v", page)
		}
	})
}

func TestOrdersArePagedByID(t *testing.T) {
	answer := func(req *http.Request) reply {
		if !strings.HasSuffix(req.URL.Path, "/v2/orders") {
			return reply{body: sampleLines}
		}
		from, _ := strconv.Atoi(req.URL.Query().Get("min_id"))
		var rows []string
		for id := max(from, 1); id <= 25 && len(rows) < 10; id++ {
			rows = append(rows, orderWith(`"id": 100`, `"id": `+strconv.Itoa(id)))
		}
		if len(rows) == 0 {
			return reply{status: 204}
		}
		return reply{body: "[" + strings.Join(rows, ",") + "]"}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		var checkpoint string
		var total int
		for i := 0; ; i++ {
			page := read(t, executor, "orders", checkpoint, past)
			total += len(page.GetOperations())
			if page.GetComplete() || i > 5 {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		if total != 25 {
			t.Errorf("read %d orders", total)
		}
	})
}

func TestRefundsAndCancellation(t *testing.T) {
	refunded := orderWith(`"status_id": 11`, `"status_id": 5`, `"refunded_amount": "0.0000"`, `"refunded_amount": "12.5000"`,
		`"payment_status": "captured"`, `"payment_status": "partially refunded"`)
	refunds := `{"id":4,"order_id":100,"total_amount":2.5,"created":"2026-01-03T00:00:00+00:00","reason":"private"},` +
		`{"id":3,"order_id":100,"total_amount":10,"created":"2026-01-02T00:00:00+00:00"}`
	each(t, shop(refunded, refunds), func(t *testing.T, executor integrations.Executor, _ *api) {
		order := read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder()
		if order.GetCancelledAt() != order.GetUpdatedAt() || len(order.GetRefunds()) != 2 ||
			!proto.Equal(order.GetRefunds()[0], &v1.OrderRefund{ExternalId: "3", OccurredAt: "2026-01-02T00:00:00Z", Total: "10"}) ||
			order.GetRefunds()[1].GetTotal() != "2.5" {
			t.Errorf("order = %v", order)
		}
	})
}

func TestDeclinedPaymentsAreNotRefunded(t *testing.T) {
	refunded := orderWith(`"payment_status": "captured"`, `"payment_status": "partially refunded"`)
	refunds := `{"id":3,"order_id":100,"total_amount":10,"created":"2026-01-02T00:00:00+00:00","payments":[{"amount":10,"is_declined":true}]},` +
		`{"id":4,"order_id":100,"total_amount":10,"created":"2026-01-03T00:00:00+00:00","payments":[{"amount":7.5,"is_declined":false},{"amount":2.5,"is_declined":true}]},` +
		`{"id":5,"order_id":100,"total_amount":3,"created":"2026-01-04T00:00:00+00:00","payments":[{"amount":3,"is_declined":false}]}`
	each(t, shop(refunded, refunds), func(t *testing.T, executor integrations.Executor, _ *api) {
		got := read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder().GetRefunds()
		if len(got) != 2 || got[0].GetExternalId() != "4" || got[0].GetTotal() != "7.5" || got[1].GetTotal() != "3" {
			t.Errorf("refunds = %v", got)
		}
	})
}

func TestLinesArePagedAndPricedAsTheStoreSells(t *testing.T) {
	line := `{"product_id":20,"name":"Journal","quantity":1,"price_ex_tax":"54.0000","price_inc_tax":"59.4000"}`
	full := "[" + strings.Repeat(line+",", 249) + line + "]"
	each(t, func(req *http.Request) reply {
		switch {
		case !strings.HasSuffix(req.URL.Path, "/products"):
			return reply{body: "[" + orderWith(`"is_tax_inclusive_pricing": false`, `"is_tax_inclusive_pricing": true`) + "]"}
		case req.URL.Query().Get("page") == "1":
			return reply{body: full}
		default:
			return reply{body: "[" + line + "]"}
		}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		lines := read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder().GetLines()
		if len(lines) != 251 || lines[0].GetUnitPrice() != "59.4" {
			t.Errorf("%d lines after %v", len(lines), s.calls)
		}
		if !strings.Contains(s.queries[0], "sort=id%3Aasc") {
			t.Errorf("query = %s", s.queries[0])
		}
	})
}

func TestOrdersOutOfOrderFailThePage(t *testing.T) {
	each(t, shop(sampleOrder+","+orderWith(`"id": 100`, `"id": 99`), ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, StreamId: "orders", SyncMode: "backfill",
			Window: past,
		})
		if err == nil {
			t.Errorf("page = %v", page)
		}
	})
}

// An order deleted during a read is left out of it, and takes no other order with it.
func TestAnOrderGoneSinceItWasListed(t *testing.T) {
	refunded := orderWith(`"payment_status": "captured"`, `"payment_status": "refunded"`)
	other := strings.Replace(refunded, `"id": 100`, `"id": 101`, 1)
	const refund = `{"data":[{"id":3,"order_id":101,"total_amount":10,"created":"2026-01-02T00:00:00+00:00"}],"meta":{}}`
	for name, gone := range map[string]func(req *http.Request) bool{
		"its lines": func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/100/products") },
		"its refunds": func(req *http.Request) bool {
			return strings.HasSuffix(req.URL.Path, "/refunds") && strings.Contains(req.URL.Query().Get("order_id:in"), "100")
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				switch {
				case gone(req):
					return reply{status: 404}
				case strings.HasSuffix(req.URL.Path, "/refunds"):
					return reply{body: refund}
				case strings.HasSuffix(req.URL.Path, "/products"):
					return reply{body: sampleLines}
				case strings.HasSuffix(req.URL.Path, "/v2/orders"):
					return reply{body: "[" + refunded + "," + other + "]"}
				default:
					return reply{body: refunded}
				}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				operations := page.GetOperations()
				if page.GetIssue().GetKind() != 0 || !page.GetComplete() || len(operations) != 1 {
					t.Fatalf("page = %v", page)
				}
				if order := operations[0].GetEvent().GetOrder(); order.GetExternalId() != "101" || len(order.GetRefunds()) != 1 {
					t.Errorf("order = %v", order)
				}
				if got := resolve(t, executor); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
					t.Errorf("resolved = %v", got)
				}
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsSkipped(t *testing.T) {
	each(t, shop(orderWith(`"inc_tax": "361.9500"`, `"inc_tax": "-1.0000"`), ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		skipped := read(t, executor, "orders", "", past).GetOperations()[0].GetSkipped()
		if skipped.GetExternalId() != "100" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE {
			t.Errorf("skipped = %v", skipped)
		}
	})
}

func TestTheTotalWithoutAGrossTotal(t *testing.T) {
	each(t, shop(orderWith(`"gross_total": {"inc_tax": "361.9500", "ex_tax": "361.9500"},`, ""), ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		assertSample(t, read(t, executor, "orders", "", past).GetOperations()[0].GetEvent().GetOrder())
	})
}

func deliver(t *testing.T, executor integrations.Executor, sent, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	result, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address,
		Headers: []*v1.CallbackHeader{{Name: "x-webhook-secret", Values: [][]byte{[]byte(sent)}}},
		Body:    []byte(body), Settings: map[string]string{"webhookSecret": secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCallbacks(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		first := deliver(t, executor, secret, sampleWebhook).GetBusinessEvents().GetNotificationReferences()
		again := deliver(t, executor, secret, sampleWebhook).GetBusinessEvents().GetNotificationReferences()
		if len(first) != 1 || first[0].GetKind() != "order" || first[0].GetId() != "100" || !proto.Equal(first[0], again[0]) {
			t.Fatalf("references = %v, %v", first, again)
		}
		later := deliver(t, executor, secret, strings.Replace(sampleWebhook, "1561479335", "1561479999", 1)).GetBusinessEvents().GetNotificationReferences()
		if later[0].GetDeliveryId() == first[0].GetDeliveryId() {
			t.Error("a later change has the same delivery id")
		}
		refund := strings.Replace(sampleWebhook, "store/order/updated", "store/order/refund/created", 1)
		if got := deliver(t, executor, secret, refund); got.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
			t.Errorf("refund = %v", got)
		}
		for name, test := range map[string]struct {
			sent, body string
			want       v1.CallbackOutcome
		}{
			"forged":        {"another-long-secret", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no secret":     {"", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another scope": {secret, `{"scope":"store/cart/created","data":{"id":"a"}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"no order":      {secret, `{"scope":"store/order/updated","data":{}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"not JSON":      {secret, `order`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			if got := deliver(t, executor, test.sent, test.body); got.GetOutcome() != test.want {
				t.Errorf("%s = %v", name, got)
			}
		}
		if len(s.calls) != 0 {
			t.Errorf("a callback made calls: %v", s.calls)
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor) *v1.ResolveNotificationResponse {
	t.Helper()
	result, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: "order", Id: "100", DeliveryId: "order:x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestResolvingAnOrder(t *testing.T) {
	each(t, shop(sampleOrder, ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		assertSample(t, resolve(t, executor).GetOperations().GetItems()[0].GetOrder())
	})
	each(t, shop(orderWith(`"captured"`, `"pending"`), ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor).GetOperations().GetItems()[0].GetIgnore(); got.GetReason() == "" {
			t.Errorf("unpaid = %v", got)
		}
	})
	each(t, fixed(reply{status: 404}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("missing = %v", got)
		}
	})
	each(t, fixed(reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || got.GetResult() != nil {
			t.Errorf("throttled = %v", got)
		}
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) v1.IssueKind {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
		VerificationSettings: map[string]string{"webhookSecret": secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetIssue().GetKind()
}

func TestSubscription(t *testing.T) {
	const hooks = `{"data":[{"id":1,"scope":"store/order/created","destination":"https://example.com/hook"},
		{"id":2,"scope":"store/order/statusUpdated","destination":"https://example.com/hook"},
		{"id":3,"scope":"store/order/updated","destination":"https://example.com/other"}],"meta":{"pagination":{"total_pages":1}}}`
	listed := func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: hooks}
		}
		return reply{body: `{"data":{}}`}
	}
	each(t, listed, func(t *testing.T, executor integrations.Executor, s *api) {
		if issue := subscribe(t, executor, true); issue != 0 {
			t.Fatal(issue)
		}
		if got, want := strings.Join(s.calls, ";"), "GET /v3/hooks;PUT /v3/hooks/1;POST /v3/hooks;POST /v3/hooks;DELETE /v3/hooks/2"; got != want {
			t.Errorf("calls = %s", got)
		}
		if !strings.Contains(s.bodies[0], `"X-Webhook-Secret":"`+secret+`"`) || !strings.Contains(s.bodies[0], `"is_active":true`) {
			t.Errorf("body = %s", s.bodies[0])
		}
		s.calls = nil
		subscribe(t, executor, false)
		if got := strings.Join(s.calls, ";"); got != "GET /v3/hooks;DELETE /v3/hooks/2;DELETE /v3/hooks/1" {
			t.Errorf("calls = %s", got)
		}
	})
	each(t, func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: hooks}
		}
		return reply{status: 422}
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		if issue := subscribe(t, executor, true); issue != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Error(issue)
		}
	})
}

func TestWebhooksOfEveryPageAndOneRemovedMeanwhile(t *testing.T) {
	each(t, func(req *http.Request) reply {
		switch {
		case req.Method == http.MethodPut:
			return reply{status: 404}
		case req.Method != http.MethodGet:
			return reply{body: `{"data":{}}`}
		case req.URL.Query().Get("page") == "2":
			return reply{body: `{"data":[{"id":7,"scope":"store/order/created","destination":"https://example.com/hook"}],"meta":{"pagination":{"total_pages":2}}}`}
		default:
			return reply{body: `{"data":[],"meta":{"pagination":{"total_pages":2}}}`}
		}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		if issue := subscribe(t, executor, true); issue != 0 {
			t.Fatal(issue)
		}
		if got, want := strings.Join(s.calls, ";"), "GET /v3/hooks;GET /v3/hooks;PUT /v3/hooks/7;POST /v3/hooks;POST /v3/hooks;POST /v3/hooks"; got != want {
			t.Errorf("calls = %s", got)
		}
	})
}

func TestASubscriptionNeedsItsSecret(t *testing.T) {
	each(t, fixed(reply{body: `{"data":[],"meta":{}}`}), func(t *testing.T, executor integrations.Executor, s *api) {
		response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
			Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: true,
		})
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(s.calls) != 0 {
			t.Errorf("%v, %v after %v", response, err, s.calls)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(bigcommerce.New(&http.Client{Transport: &api{answer: emptyStore}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, bigcommerce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != "abc123" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
