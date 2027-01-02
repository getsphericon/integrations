package bigcommerce_test

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/getsphericon/integrations/providers/bigcommerce"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status  int
	body    string
	failure error
}

// api answers "METHOD /path" below the store and keeps what it was asked.
type api struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []url.Values
	bodies  []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.bigcommerce.com" || !strings.HasPrefix(req.URL.Path, "/stores/abc123/") ||
		req.Header.Get("X-Auth-Token") != "example-token" || req.Header.Get("Accept") != "application/json" {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/stores/abc123"))
	s.queries = append(s.queries, req.URL.Query())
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
			require.NoError(t, registry.Register(bigcommerce.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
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
	require.NoError(t, err)
	return page
}

// everything reads a stream to its end.
func everything(t *testing.T, executor integrations.Executor, stream string, window *v1.ImportReadWindow) []*v1.ImportOperation {
	t.Helper()
	var all []*v1.ImportOperation
	var checkpoint string
	for range 9 {
		page := read(t, executor, stream, checkpoint, window)
		require.Nil(t, page.GetIssue())
		all = append(all, page.GetOperations()...)
		if page.GetComplete() {
			return all
		}
		checkpoint = string(page.GetCheckpoint())
	}
	require.FailNow(t, "the import does not end")
	return nil
}

// emptyStore answers the check of a store that holds nothing.
func emptyStore(req *http.Request) reply {
	if strings.HasSuffix(req.URL.Path, "/v3/customers") {
		return reply{body: `{"data":[],"meta":{}}`}
	}
	return reply{body: `[]`}
}

func TestTheStoreHashIsTheAccount(t *testing.T) {
	for name, typed := range map[string]string{
		"the hash":     "abc123",
		"the API path": " https://api.bigcommerce.com/stores/abc123/v3/ ",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, emptyStore, func(t *testing.T, executor integrations.Executor, _ *api) {
				report := check(t, executor, map[string]string{"storeHash": typed, "accessToken": "example-token"})
				assert.Equal(t, "abc123", report.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
		})
	}
	for name, typed := range map[string]string{"nothing": "", "another path": "abc/../def", "a domain": "example.com"} {
		t.Run(name, func(t *testing.T) {
			each(t, emptyStore, func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, map[string]string{"storeHash": typed, "accessToken": "example-token"})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				assert.Empty(t, s.calls)
			})
		})
	}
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
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, _ *api) {
				report := check(t, executor, credentials)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				for _, stream := range []string{"customers", "orders"} {
					page := read(t, executor, stream, "", past)
					assert.Equal(t, test.want, page.GetIssue().GetKind(), stream)
					assert.False(t, page.GetComplete(), stream)
					assert.Empty(t, page.GetOperations(), stream)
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
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		streams := report.GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "customers", streams[0].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[0].GetIssue().GetKind())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, streams[1].GetAvailability())
	})
}

func customers(from, to int) string {
	rows := lo.Times(to-from+1, func(i int) object {
		id := from + i
		return object{
			"id": id, "email": fmt.Sprintf("c%d@example.com", id), "first_name": "Jane", "last_name": "Doe", "phone": "+1 (415) 555-0100",
			"accepts_product_review_abandoned_cart_emails": true,
		}
	})
	return jsontest.Of(object{"data": rows, "meta": object{"cursor_pagination": object{"end_cursor": fmt.Sprintf("after%d", to)}}})
}

func subscriber(id int, source string, consents ...any) object {
	return object{
		"id": id, "email": fmt.Sprintf("s%d@example.com", id), "first_name": "", "last_name": "", "source": source,
		"consents": append(list{}, consents...), "date_modified": "2026-12-01T10:00:00Z",
	}
}

func TestCustomersThenStorefrontSubscribers(t *testing.T) {
	answer := func(req *http.Request) reply {
		query := req.URL.Query()
		if strings.HasSuffix(req.URL.Path, "/subscribers") {
			if query.Get("source") != "storefront" {
				return reply{status: 500}
			}
			rows := map[string]list{
				"1": {
					subscriber(1, "storefront", "marketing_newsletter"), subscriber(2, "storefront"),
					subscriber(3, "order", "marketing_newsletter"), subscriber(4, "custom", "marketing_newsletter"),
				},
				"2": {subscriber(5, "storefront", "marketing_newsletter")},
			}[query.Get("page")]
			return reply{body: jsontest.Of(object{"data": append(list{}, rows...), "meta": object{"pagination": object{"total_pages": 2}}})}
		}
		if query.Get("after") == "after50" {
			return reply{body: customers(51, 52)}
		}
		return reply{body: customers(1, 50)}
	}
	want := lo.Times(52, func(i int) string { return fmt.Sprintf("c%d@example.com", i+1) })
	want = append(want, "s5@example.com", "s1@example.com")
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		var emails, subscribed []string
		for _, operation := range everything(t, executor, "customers", nil) {
			customer := operation.GetCustomer()
			emails = append(emails, customer.GetEmail())
			subscription := customer.GetEmailSubscription()
			if subscription.GetState() == v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED {
				subscribed = append(subscribed, customer.GetExternalId())
				assert.Equal(t, "2026-12-01T10:00:00Z", subscription.GetRecordedAt().AsTime().Format(time.RFC3339))
				continue
			}
			assert.Nil(t, subscription, customer.GetExternalId())
			assert.Equal(t, "+14155550100", customer.GetPhone(), customer.GetExternalId())
		}
		assert.Equal(t, want, emails)
		assert.Equal(t, []string{"subscriber-5", "subscriber-1"}, subscribed)
	})
}

func TestCustomersChangedInAPeriod(t *testing.T) {
	each(t, fixed(reply{body: `{"data":[],"meta":{}}`}), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "customers", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		assert.Nil(t, page.GetIssue())
		assert.Equal(t, []url.Values{{
			"limit": {"50"}, "date_modified:min": {"2026-12-01T09:59:59Z"}, "date_modified:max": {"2026-12-01T11:00:01Z"},
		}}, s.queries)
	})
}

func TestAPageWithoutItsList(t *testing.T) {
	const (
		missing     = `{"meta":{"pagination":{"total_pages":1}}}`
		empty       = `{"data":[],"meta":{"pagination":{"total_pages":1}}}`
		subscribers = `{"s":true,"p":1}`
	)
	for name, test := range map[string]struct {
		body, checkpoint string
		want             v1.IssueKind
		complete, next   bool
	}{
		"customers missing":   {missing, "", v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false, false},
		"subscribers missing": {missing, subscribers, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false, false},
		// The subscribers follow the customers.
		"customers empty":   {empty, "", v1.IssueKind_ISSUE_KIND_UNSPECIFIED, false, true},
		"subscribers empty": {empty, subscribers, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "customers", test.checkpoint, nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.Equal(t, test.complete, page.GetComplete())
				assert.Equal(t, test.next, len(page.GetCheckpoint()) != 0)
			})
		})
	}
}

// order is the order of testdata after changes.
func order(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	if len(changes) == 0 {
		return sampleOrder
	}
	return jsontest.Edit(t, sampleOrder, changes...)
}

// array is a JSON array of documents.
func array(documents ...string) string {
	items := lo.Map(documents, func(document string, _ int) json.RawMessage { return json.RawMessage(document) })
	return jsontest.Of(items)
}

// shop holds one order and its refunds.
func shop(order string, refunds ...any) func(*http.Request) reply {
	returned := jsontest.Of(object{"data": append(list{}, refunds...), "meta": object{}})
	return func(req *http.Request) reply {
		switch path := req.URL.Path; {
		case strings.HasSuffix(path, "/products"):
			return reply{body: sampleLines}
		case strings.HasSuffix(path, "/payment_actions/refunds"):
			return reply{body: returned}
		case strings.HasSuffix(path, "/v2/orders"):
			return reply{body: array(order)}
		default:
			return reply{body: order}
		}
	}
}

// pastOrder is the one order of a read of the past ones.
func pastOrder(t *testing.T, executor integrations.Executor) *v1.Order {
	t.Helper()
	page := read(t, executor, "orders", "", past)
	require.Nil(t, page.GetIssue())
	require.Len(t, page.GetOperations(), 1)
	order := page.GetOperations()[0].GetEvent().GetOrder()
	require.NotNil(t, order)
	return order
}

func assertSample(t *testing.T, order *v1.Order) {
	t.Helper()
	want := &v1.Order{
		ExternalId: "100", OccurredAt: "2018-01-10T21:05:30Z", UpdatedAt: "2018-12-05T20:16:55Z",
		Currency: "USD", Total: "361.95", Email: "jane@example.com",
		Lines: []*v1.OrderLine{{ProductId: "20", VariantId: "99", Name: "Journal", Sku: "J-1", Quantity: "2", UnitPrice: "54"}},
	}
	assert.Empty(t, cmp.Diff(want, order, protocmp.Transform()))
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

func TestWhichOrdersWerePaid(t *testing.T) {
	payment := func(status string) jsontest.Change { return jsontest.Replace("/payment_status", status) }
	status := func(id int) jsontest.Change { return jsontest.Replace("/status_id", id) }
	for name, test := range map[string]struct {
		changes []jsontest.Change
		paid    bool
	}{
		"captured":                  {nil, true},
		"only authorized":           {[]jsontest.Change{payment("authorized")}, false},
		"incomplete":                {[]jsontest.Change{status(0)}, false},
		"declined":                  {[]jsontest.Change{status(6)}, false},
		"archived":                  {[]jsontest.Change{jsontest.Replace("/is_deleted", true)}, false},
		"offline, awaiting":         {[]jsontest.Change{payment("")}, false},
		"offline, refunded":         {[]jsontest.Change{payment(""), status(4)}, true},
		"offline, partly refunded":  {[]jsontest.Change{payment(""), status(14)}, true},
		"offline, completed":        {[]jsontest.Change{payment(""), status(10)}, true},
		"completed, not yet paid":   {[]jsontest.Change{payment("capture pending"), status(10)}, false},
		"created after the request": {[]jsontest.Change{jsontest.Replace("/date_created", "Sun, 10 Jan 2027 21:05:30 +0000")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(order(t, test.changes...)), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				assert.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				if !test.paid {
					assert.Empty(t, page.GetOperations())
					return
				}
				require.Len(t, page.GetOperations(), 1)
				assert.Equal(t, "100", page.GetOperations()[0].GetEvent().GetOrder().GetExternalId())
			})
		})
	}
}

func TestAPastOrder(t *testing.T) {
	each(t, shop(sampleOrder), func(t *testing.T, executor integrations.Executor, s *api) {
		assertSample(t, pastOrder(t, executor))
		// An order without refunds asks for none.
		require.Equal(t, []string{"GET /v2/orders", "GET /v2/orders/100/products"}, s.calls)
		assert.Equal(t, url.Values{"sort": {"id:asc"}, "limit": {"10"}, "max_date_created": {"2026-12-01T00:00:01Z"}}, s.queries[0])
		changed := read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"})
		assert.Nil(t, changed.GetIssue())
		require.Greater(t, len(s.queries), 2)
		assert.Equal(t, url.Values{
			"sort": {"id:asc"}, "limit": {"10"}, "min_date_modified": {"2026-12-01T09:59:59Z"}, "max_date_modified": {"2026-12-01T11:00:01Z"},
		}, s.queries[2])
		unbounded := read(t, executor, "orders", "", nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, unbounded.GetIssue().GetKind())
	})
}

func TestOrdersArePagedByID(t *testing.T) {
	for name, count := range map[string]int{"the last page is short": 25, "the last page is empty": 20} {
		t.Run(name, func(t *testing.T) {
			var orders, want []string
			for id := 1; id <= count; id++ {
				orders = append(orders, order(t, jsontest.Replace("/id", id)))
				want = append(want, strconv.Itoa(id))
			}
			answer := func(req *http.Request) reply {
				if !strings.HasSuffix(req.URL.Path, "/v2/orders") {
					return reply{body: sampleLines}
				}
				from, _ := strconv.Atoi(req.URL.Query().Get("min_id"))
				from = max(from, 1)
				if from > count {
					return reply{status: 204}
				}
				return reply{body: array(orders[from-1 : min(from+9, count)]...)}
			}
			each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
				var got []string
				for _, operation := range everything(t, executor, "orders", past) {
					got = append(got, operation.GetEvent().GetOrder().GetExternalId())
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

func refund(id, order int, total float64, created string) object {
	return object{"id": id, "order_id": order, "total_amount": total, "created": created}
}

func TestRefundsAndCancellation(t *testing.T) {
	refunded := order(t, jsontest.Replace("/status_id", 5), jsontest.Replace("/refunded_amount", "12.5000"),
		jsontest.Replace("/payment_status", "partially refunded"))
	explained := refund(4, 100, 2.5, "2026-01-03T00:00:00+00:00")
	explained["reason"] = "private"
	each(t, shop(refunded, explained, refund(3, 100, 10, "2026-01-02T00:00:00+00:00")), func(t *testing.T, executor integrations.Executor, _ *api) {
		order := pastOrder(t, executor)
		assert.Equal(t, "2018-12-05T20:16:55Z", order.GetUpdatedAt())
		assert.Equal(t, order.GetUpdatedAt(), order.GetCancelledAt())
		assert.Empty(t, cmp.Diff([]*v1.OrderRefund{
			{ExternalId: "3", OccurredAt: "2026-01-02T00:00:00Z", Total: "10"},
			{ExternalId: "4", OccurredAt: "2026-01-03T00:00:00Z", Total: "2.5"},
		}, order.GetRefunds(), protocmp.Transform()))
	})
}

func TestDeclinedPaymentsAreNotRefunded(t *testing.T) {
	paid := func(refund object, payments ...any) object {
		refund["payments"] = payments
		return refund
	}
	part := func(amount float64, declined bool) object { return object{"amount": amount, "is_declined": declined} }
	each(t, shop(order(t, jsontest.Replace("/payment_status", "partially refunded")),
		paid(refund(3, 100, 10, "2026-01-02T00:00:00+00:00"), part(10, true)),
		paid(refund(4, 100, 10, "2026-01-03T00:00:00+00:00"), part(7.5, false), part(2.5, true)),
		paid(refund(5, 100, 3, "2026-01-04T00:00:00+00:00"), part(3, false)),
	), func(t *testing.T, executor integrations.Executor, _ *api) {
		assert.Empty(t, cmp.Diff([]*v1.OrderRefund{
			{ExternalId: "4", OccurredAt: "2026-01-03T00:00:00Z", Total: "7.5"},
			{ExternalId: "5", OccurredAt: "2026-01-04T00:00:00Z", Total: "3"},
		}, pastOrder(t, executor).GetRefunds(), protocmp.Transform()))
	})
}

func TestLinesArePagedAndPricedAsTheStoreSells(t *testing.T) {
	line := list{object{"product_id": 20, "name": "Journal", "quantity": 1, "price_ex_tax": "54.0000", "price_inc_tax": "59.4000"}}
	full, last := jsontest.Of(slices.Repeat(line, 250)), jsontest.Of(line)
	orders := array(order(t, jsontest.Replace("/is_tax_inclusive_pricing", true)))
	each(t, func(req *http.Request) reply {
		switch {
		case !strings.HasSuffix(req.URL.Path, "/products"):
			return reply{body: orders}
		case req.URL.Query().Get("page") == "1":
			return reply{body: full}
		default:
			return reply{body: last}
		}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		lines := pastOrder(t, executor).GetLines()
		require.Len(t, lines, 251)
		assert.Equal(t, "59.4", lines[0].GetUnitPrice())
		require.Equal(t, []string{"GET /v2/orders", "GET /v2/orders/100/products", "GET /v2/orders/100/products"}, s.calls)
		assert.Equal(t, "id:asc", s.queries[0].Get("sort"))
		assert.Equal(t, url.Values{"limit": {"250"}, "page": {"2"}}, s.queries[2])
	})
}

func TestOrdersOutOfOrderFailThePage(t *testing.T) {
	orders := array(sampleOrder, order(t, jsontest.Replace("/id", 99)))
	each(t, func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/v2/orders") {
			return reply{body: orders}
		}
		return reply{body: sampleLines}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		_, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, StreamId: "orders", SyncMode: "backfill",
			Window: past,
		})
		// The executor keeps the adapter's own error to itself, so the calls show that it gave up on the list.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{"GET /v2/orders"}, s.calls)
	})
}

// An order deleted during a read is left out of it, and takes no other order with it.
func TestAnOrderGoneSinceItWasListed(t *testing.T) {
	refunded := order(t, jsontest.Replace("/payment_status", "refunded"))
	orders := array(refunded, jsontest.Edit(t, refunded, jsontest.Replace("/id", 101)))
	refunds := jsontest.Of(object{"data": list{refund(3, 101, 10, "2026-01-02T00:00:00+00:00")}, "meta": object{}})
	for name, gone := range map[string]func(req *http.Request) bool{
		"its lines": func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/100/products") },
		"its refunds": func(req *http.Request) bool {
			return strings.HasSuffix(req.URL.Path, "/refunds") && slices.Contains(strings.Split(req.URL.Query().Get("order_id:in"), ","), "100")
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				switch {
				case gone(req):
					return reply{status: 404}
				case strings.HasSuffix(req.URL.Path, "/refunds"):
					return reply{body: refunds}
				case strings.HasSuffix(req.URL.Path, "/products"):
					return reply{body: sampleLines}
				case strings.HasSuffix(req.URL.Path, "/v2/orders"):
					return reply{body: orders}
				default:
					return reply{body: refunded}
				}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				assert.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				require.Len(t, page.GetOperations(), 1)
				order := page.GetOperations()[0].GetEvent().GetOrder()
				assert.Equal(t, "101", order.GetExternalId())
				assert.Len(t, order.GetRefunds(), 1)
				assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, resolve(t, executor).GetIgnored())
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsSkipped(t *testing.T) {
	each(t, shop(order(t, jsontest.Replace("/gross_total/inc_tax", "-1.0000"))), func(t *testing.T, executor integrations.Executor, _ *api) {
		operations := read(t, executor, "orders", "", past).GetOperations()
		require.Len(t, operations, 1)
		assert.Equal(t, "100", operations[0].GetSkipped().GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, operations[0].GetSkipped().GetReason())
	})
}

func TestTheTotalWithoutAGrossTotal(t *testing.T) {
	each(t, shop(order(t, jsontest.Remove("/gross_total"))), func(t *testing.T, executor integrations.Executor, _ *api) {
		assertSample(t, pastOrder(t, executor))
	})
}

func deliver(t *testing.T, executor integrations.Executor, sent, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	result, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address,
		Headers: []*v1.CallbackHeader{{Name: "x-webhook-secret", Values: [][]byte{[]byte(sent)}}},
		Body:    []byte(body), Settings: map[string]string{"webhookSecret": secret},
	})
	require.NoError(t, err)
	return result
}

// reference is what a genuine delivery names.
func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	result := deliver(t, executor, secret, body)
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, result.GetOutcome())
	references := result.GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	assert.Equal(t, "order", references[0].GetKind())
	assert.Equal(t, "100", references[0].GetId())
	return references[0]
}

func TestACallbackNamesItsOrder(t *testing.T) {
	// The delivery id is that of the bytes, so both bodies are written anew.
	change := jsontest.Edit(t, sampleWebhook, jsontest.Replace("/created_at", 1561479335))
	later := jsontest.Edit(t, sampleWebhook, jsontest.Replace("/created_at", 1561479999))
	refunded := jsontest.Edit(t, sampleWebhook, jsontest.Replace("/scope", "store/order/refund/created"))
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		first := reference(t, executor, sampleWebhook)
		assert.NotEmpty(t, first.GetDeliveryId())
		assert.Empty(t, cmp.Diff(first, reference(t, executor, sampleWebhook), protocmp.Transform()))
		assert.NotEqual(t, reference(t, executor, change).GetDeliveryId(), reference(t, executor, later).GetDeliveryId())
		reference(t, executor, refunded)
		assert.Empty(t, s.calls)
	})
}

func TestCallbacksThatAreNotTaken(t *testing.T) {
	for name, test := range map[string]struct {
		sent, body string
		want       v1.CallbackOutcome
	}{
		"forged":         {"another-long-secret", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no secret sent": {"", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another scope":  {secret, `{"scope":"store/cart/created","data":{"id":"a"}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"no order":       {secret, `{"scope":"store/order/updated","data":{}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"not JSON":       {secret, `order`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				got := deliver(t, executor, test.sent, test.body)
				assert.Equal(t, test.want, got.GetOutcome())
				assert.Nil(t, got.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				// The delivery carries the empty secret, which is all that an empty one asks of it.
				reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address,
					Headers: []*v1.CallbackHeader{{Name: "x-webhook-secret", Values: [][]byte{[]byte("")}}},
					Body:    []byte(sampleWebhook), Settings: settings,
				})
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor) *v1.ResolveNotificationResponse {
	t.Helper()
	result, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: "order", Id: "100", DeliveryId: "order:x"},
	})
	require.NoError(t, err)
	return result
}

func TestResolvingAnOrder(t *testing.T) {
	t.Run("paid", func(t *testing.T) {
		each(t, shop(sampleOrder), func(t *testing.T, executor integrations.Executor, _ *api) {
			items := resolve(t, executor).GetOperations().GetItems()
			require.Len(t, items, 1)
			assertSample(t, items[0].GetOrder())
		})
	})
	t.Run("unpaid", func(t *testing.T) {
		each(t, shop(order(t, jsontest.Replace("/payment_status", "pending"))), func(t *testing.T, executor integrations.Executor, _ *api) {
			items := resolve(t, executor).GetOperations().GetItems()
			require.Len(t, items, 1)
			assert.Contains(t, items[0].GetIgnore().GetReason(), "not paid")
		})
	})
	t.Run("missing", func(t *testing.T) {
		each(t, fixed(reply{status: 404}), func(t *testing.T, executor integrations.Executor, _ *api) {
			got := resolve(t, executor)
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, got.GetIgnored())
		})
	})
	t.Run("throttled", func(t *testing.T) {
		each(t, fixed(reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
			got := resolve(t, executor)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, got.GetIssue().GetKind())
			assert.Nil(t, got.GetResult())
		})
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.Issue {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
		VerificationSettings: map[string]string{"webhookSecret": secret},
	})
	require.NoError(t, err)
	return response.GetIssue()
}

func hook(id int, scope, destination string) object {
	return object{"id": id, "scope": scope, "destination": destination}
}

// hooks is a page of the store's webhooks.
func hooks(pages int, entries ...any) string {
	return jsontest.Of(object{"data": append(list{}, entries...), "meta": object{"pagination": object{"total_pages": pages}}})
}

func TestSubscription(t *testing.T) {
	present := hooks(1, hook(1, "store/order/created", address), hook(2, "store/order/statusUpdated", address),
		hook(3, "store/order/updated", "https://example.com/other"))
	// store lists the webhooks and answers every change alike.
	store := func(change reply) func(*http.Request) reply {
		return func(req *http.Request) reply {
			if req.Method == http.MethodGet {
				return reply{body: present}
			}
			return change
		}
	}
	t.Run("turned on and off", func(t *testing.T) {
		each(t, store(reply{body: `{"data":{}}`}), func(t *testing.T, executor integrations.Executor, s *api) {
			require.Nil(t, subscribe(t, executor, true))
			assert.Equal(t, []string{"GET /v3/hooks", "PUT /v3/hooks/1", "POST /v3/hooks", "POST /v3/hooks", "DELETE /v3/hooks/2"}, s.calls)
			require.Len(t, s.bodies, 3)
			for i, scope := range []string{"store/order/created", "store/order/updated", "store/order/refund/created"} {
				jsontest.Same(t, []byte(s.bodies[i]), jsontest.Of(object{
					"scope": scope, "destination": address, "is_active": true, "headers": object{"X-Webhook-Secret": secret},
				}))
			}
			s.calls = nil
			assert.Nil(t, subscribe(t, executor, false))
			assert.Equal(t, []string{"GET /v3/hooks", "DELETE /v3/hooks/2", "DELETE /v3/hooks/1"}, s.calls)
		})
	})
	t.Run("address refused", func(t *testing.T) {
		each(t, store(reply{status: 422}), func(t *testing.T, executor integrations.Executor, _ *api) {
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, subscribe(t, executor, true).GetKind())
		})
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
			return reply{body: hooks(2, hook(7, "store/order/created", address))}
		default:
			return reply{body: hooks(2)}
		}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		require.Nil(t, subscribe(t, executor, true))
		assert.Equal(t, []string{
			"GET /v3/hooks", "GET /v3/hooks", "PUT /v3/hooks/7", "POST /v3/hooks", "POST /v3/hooks", "POST /v3/hooks",
		}, s.calls)
	})
}

func TestASubscriptionNeedsItsSecret(t *testing.T) {
	each(t, fixed(reply{body: `{"data":[],"meta":{}}`}), func(t *testing.T, executor integrations.Executor, s *api) {
		response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
			Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "abc123", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: true,
		})
		require.NoError(t, err)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, response.GetIssue().GetKind())
		assert.Empty(t, s.calls)
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(bigcommerce.New(&http.Client{Transport: &api{answer: emptyStore}})))
	integrationstest.SettingsVersions(t, registry, bigcommerce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, "abc123", report.GetAccountId())
		})
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: bigcommerce.ID, SettingsVersion: 1, Id: "other", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "customers", SyncMode: "all"})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "orders", Url: "https://example.com/hook", Active: true, VerificationSettings: map[string]string{"webhookSecret": "example-secret"}})
			return reply.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: another, Reference: &v1.NotificationReference{Kind: "order", Id: "100", DeliveryId: "order:x"}})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}
