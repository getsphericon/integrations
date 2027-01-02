package magento_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/magento"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/testing/protocmp"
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
	pairs := lo.Map(slices.Sorted(maps.Keys(params)), func(name string, _ int) string {
		return url.QueryEscape(name) + "=" + url.QueryEscape(params[name])
	})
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
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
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

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

const empty = `{"items":[],"total_count":0}`

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// found is a page of a search that total rows pass.
func found(total int, rows ...any) reply {
	return reply{body: jsontest.Of(object{"items": append(list{}, rows...), "total_count": total})}
}

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *shop)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &shop{answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(magento.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// at is the credentials of the store at the address as it was typed.
func at(typed string) map[string]string {
	values := maps.Clone(credentials)
	values["storeUrl"] = typed
	return values
}

func checkRequest(credentials map[string]string) *v1.CheckConnectionRequest {
	return &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: magento.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), checkRequest(credentials))
	require.NoError(t, err)
	return report
}

func readRequest(stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: magento.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), readRequest(stream, checkpoint, window))
	require.NoError(t, err)
	return page
}

func TestOneStoreTypedTwoWaysIsOneAccount(t *testing.T) {
	each(t, fixed(reply{body: empty}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		for name, typed := range map[string]string{
			"no scheme":        "example.com/shop",
			"another spelling": " HTTPS://Example.COM.:443/shop/ ",
			"the admin":        "https://example.com/shop/admin/dashboard",
			"the API":          "https://example.com/shop/rest/V1",
		} {
			t.Run(name, func(t *testing.T) {
				report := check(t, executor, at(typed))
				assert.Equal(t, "example.com/shop", report.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
		}
	})
}

func TestAnAddressThatIsNoPublicStoreIsRefused(t *testing.T) {
	each(t, fixed(reply{body: empty}), func(t *testing.T, executor integrations.Executor, s *shop) {
		for name, typed := range map[string]string{
			"empty":          "",
			"no TLS":         "http://example.com",
			"a user":         "https://user@example.com",
			"another port":   "https://example.com:8443",
			"a local name":   "https://localhost",
			"a literal IPv6": "https://[::1]",
		} {
			t.Run(name, func(t *testing.T) {
				report := check(t, executor, at(typed))
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
			})
		}
		assert.Empty(t, s.calls)
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused keys":     {reply{status: 401, body: `{"message":"The signature is invalid."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"not given":        {reply{status: 401, body: `{"message":"The consumer isn't authorized to access %resources."}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no API there":     {reply{status: 404, body: `{}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":         {reply{status: 301}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":        {reply{status: 429, body: `slow down`, media: "text/plain"}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"token cut short":  {reply{status: 400, body: `{"message":"The token length is invalid. Check the length and try again."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"clock set wrong":  {reply{status: 400, body: `{"message":"Incorrect timestamp value in the oauth_timestamp parameter"}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"maintenance page": {reply{body: `<html>Back soon</html>`, media: "text/html"}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, _ *shop) {
				report := check(t, executor, credentials)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				for _, stream := range []string{"customers", "orders"} {
					page := read(t, executor, stream, "", &v1.ImportReadWindow{UpdatedFrom: "2026-01-01T00:00:00Z", UpdatedUntil: "2026-02-01T00:00:00Z"})
					assert.Equal(t, test.want, page.GetIssue().GetKind(), stream)
					assert.False(t, page.GetComplete(), stream)
					assert.Empty(t, page.GetOperations(), stream)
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
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		streams := report.GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "customers", streams[0].GetId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, streams[0].GetAvailability())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[1].GetIssue().GetKind())
	})
}

func TestTheDefaultClientRefusesAPrivateAddress(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
			t.Run(mode+"/"+host, func(t *testing.T) {
				// A connection that nobody takes looks the same in the report, so the dialer's own error is read.
				var dialed []error
				traced := func(ctx context.Context) context.Context {
					return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
						ConnectDone: func(_, _ string, err error) { dialed = append(dialed, err) },
					})
				}
				registry := executor.NewRegistry()
				require.NoError(t, registry.Register(magento.New(nil)))
				var executor integrations.Executor = registry
				if mode == "grpc" {
					executor = integrationstest.Remote(t, registry, grpc.UnaryInterceptor(
						func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
							return handler(traced(ctx), req)
						}))
				}
				report, err := executor.CheckConnection(traced(t.Context()), checkRequest(at(host)))
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
				require.Len(t, dialed, 1)
				assert.ErrorIs(t, dialed[0], ssrf.ErrProhibitedIP)
			})
		}
	}
}

func customer(id int, subscribed bool) object {
	return object{
		"id": id, "email": fmt.Sprintf("c%d@example.com", id), "firstname": "Jane", "lastname": "Doe",
		"addresses": list{
			object{"telephone": "555"}, object{"telephone": "+1 (415) 555-0199"}, object{"telephone": "+1 (415) 555-0100", "default_billing": true},
		},
		"extension_attributes": object{"is_subscribed": subscribed},
	}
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

// filters are the filters of a search, each after the number of its group.
func filters(query url.Values) []string {
	var all []string
	for group := 0; ; group++ {
		for i := 0; ; i++ {
			prefix := fmt.Sprintf("searchCriteria[filterGroups][%d][filters][%d]", group, i)
			if !query.Has(prefix + "[field]") {
				if i == 0 {
					return all
				}
				break
			}
			all = append(all, fmt.Sprintf("%d: %s %s %s", group, query.Get(prefix+"[field]"), query.Get(prefix+"[conditionType]"), query.Get(prefix+"[value]")))
		}
	}
}

func TestCustomersArePagedByID(t *testing.T) {
	answer := func(req *http.Request) reply {
		from := after(req.URL.Query())
		var rows list
		for id := from + 1; id <= 120 && len(rows) < 50; id++ {
			rows = append(rows, customer(id, id == 1))
		}
		return found(120-from, rows...)
	}
	want := lo.Times(120, func(i int) *v1.Customer {
		id := i + 1
		return &v1.Customer{
			ExternalId: strconv.Itoa(id), Email: fmt.Sprintf("c%d@example.com", id), Phone: "+14155550100", FirstName: "Jane", LastName: "Doe",
		}
	})
	want[0].EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *shop) {
		var got []*v1.Customer
		var checkpoint string
		for complete := false; !complete; {
			require.Less(t, len(s.calls), 3, "the import does not end")
			page := read(t, executor, "customers", checkpoint, nil)
			require.Nil(t, page.GetIssue())
			for _, operation := range page.GetOperations() {
				got = append(got, operation.GetCustomer())
			}
			complete, checkpoint = page.GetComplete(), string(page.GetCheckpoint())
		}
		assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
	})
}

// orderWith is the order of testdata after changes.
func orderWith(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	if len(changes) == 0 {
		return sampleOrder
	}
	return jsontest.Edit(t, sampleOrder, changes...)
}

func orders(order, memos string) func(*http.Request) reply {
	return func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/creditmemos") {
			return reply{body: memos}
		}
		return found(1, json.RawMessage(order))
	}
}

// onlyOrder is the order of a page that has nothing else.
func onlyOrder(t *testing.T, page *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	require.Len(t, page.GetOperations(), 1)
	order := page.GetOperations()[0].GetEvent().GetOrder()
	require.NotNil(t, order)
	return order
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

func TestPastAndChangedOrders(t *testing.T) {
	each(t, orders(sampleOrder, empty), func(t *testing.T, executor integrations.Executor, s *shop) {
		page := read(t, executor, "orders", "", past)
		assert.True(t, page.GetComplete())
		assert.Empty(t, cmp.Diff(&v1.Order{
			ExternalId: "100", OccurredAt: "2026-01-10T21:05:30Z", UpdatedAt: "2026-01-12T08:00:00Z",
			Currency: "USD", Total: "36.39", Email: "jane@example.com",
			Lines: []*v1.OrderLine{{ProductId: "62", VariantId: "56", Name: "Hoodie", Sku: "MH01-XS-Black", Quantity: "1", UnitPrice: "31.39"}},
		}, onlyOrder(t, page), protocmp.Transform()))
		require.Equal(t, []string{"/orders"}, s.calls)
		assert.Equal(t, []string{"0: created_at lt 20261201000000"}, filters(s.queries[0]))

		read(t, executor, "orders", "90", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		require.Equal(t, []string{"/orders", "/orders"}, s.calls)
		assert.Equal(t, []string{
			"0: updated_at gteq 20261201100000", "1: updated_at lt 20261201110001", "2: entity_id gt 90",
		}, filters(s.queries[1]))

		unbounded := read(t, executor, "orders", "", nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, unbounded.GetIssue().GetKind())
		assert.Len(t, s.calls, 2)
	})
}

func TestWhichOrdersWerePaid(t *testing.T) {
	paid := func(amount any) jsontest.Change { return jsontest.Replace("/base_total_paid", amount) }
	left := func(amount any) jsontest.Change { return jsontest.Add("/base_total_canceled", amount) }
	canceled := jsontest.Replace("/state", "canceled")
	for name, test := range map[string]struct {
		changes []jsontest.Change
		paid    bool
	}{
		"paid in full":               {nil, true},
		"not paid":                   {[]jsontest.Change{jsontest.Remove("/base_total_paid")}, false},
		"partly paid":                {[]jsontest.Change{paid(10)}, false},
		"partly paid, canceled":      {[]jsontest.Change{paid(10), left(26.39), canceled}, true},
		"partly invoiced, canceled":  {[]jsontest.Change{paid(10), left(26.39)}, true},
		"canceled in part, owing":    {[]jsontest.Change{paid(10), left(16.39)}, false},
		"nothing paid, all canceled": {[]jsontest.Change{paid(0), left(36.39)}, false},
		"partly paid, returned":      {[]jsontest.Change{paid(10), jsontest.Add("/base_total_refunded", 1)}, true},
		"canceled unpaid":            {[]jsontest.Change{jsontest.Remove("/base_total_paid"), canceled}, false},
		"created after the request":  {[]jsontest.Change{jsontest.Replace("/created_at", "2027-01-10 21:05:30")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, orders(orderWith(t, test.changes...), empty), func(t *testing.T, executor integrations.Executor, _ *shop) {
				page := read(t, executor, "orders", "", past)
				assert.True(t, page.GetComplete())
				if !test.paid {
					assert.Empty(t, page.GetOperations())
					return
				}
				assert.Equal(t, "100", onlyOrder(t, page).GetExternalId())
			})
		})
	}
}

func memo(id, order, state int, total any, created string) object {
	return object{"entity_id": id, "order_id": order, "state": state, "base_grand_total": total, "created_at": created}
}

func TestRefundsAndCancellation(t *testing.T) {
	order := orderWith(t, jsontest.Replace("/state", "canceled"), jsontest.Add("/base_total_refunded", 12.5))
	memos := found(3,
		memo(3, 100, 2, 10, "2026-01-11 00:00:00"), memo(4, 100, 3, 9, "2026-01-11 00:00:00"), memo(5, 100, 2, 2.5, "2026-01-12 00:00:00"))
	each(t, orders(order, memos.body), func(t *testing.T, executor integrations.Executor, s *shop) {
		got := onlyOrder(t, read(t, executor, "orders", "", past))
		assert.Equal(t, "2026-01-12T08:00:00Z", got.GetUpdatedAt())
		assert.Equal(t, got.GetUpdatedAt(), got.GetCancelledAt())
		assert.Empty(t, cmp.Diff([]*v1.OrderRefund{
			{ExternalId: "3", OccurredAt: "2026-01-11T00:00:00Z", Total: "10"}, {ExternalId: "5", OccurredAt: "2026-01-12T00:00:00Z", Total: "2.5"},
		}, got.GetRefunds(), protocmp.Transform()))
		require.Equal(t, []string{"/orders", "/creditmemos"}, s.calls)
		assert.Equal(t, []string{"0: order_id eq 100"}, filters(s.queries[1]))
	})
}

func TestTheMoneyReceived(t *testing.T) {
	for name, test := range map[string]struct {
		changes         []jsontest.Change
		total, quantity string
	}{
		"canceled in part": {[]jsontest.Change{
			jsontest.Replace("/base_total_paid", 10), jsontest.Add("/base_total_canceled", 26.39),
			jsontest.Replace("/items/0/qty_ordered", 3), jsontest.Add("/items/0/qty_canceled", 2),
		}, "10", "1"},
		"partly paid, returned": {[]jsontest.Change{jsontest.Replace("/base_total_paid", 10), jsontest.Add("/base_total_refunded", 1)}, "10", "1"},
		"store credit and gift card": {[]jsontest.Change{
			jsontest.Add("/extension_attributes", object{"base_customer_balance_amount": 5, "base_gift_cards_amount": 2}),
		}, "43.39", "1"},
		"the same on the order": {[]jsontest.Change{
			jsontest.Add("/base_customer_balance_amount", 5), jsontest.Add("/base_gift_cards_amount", 2),
		}, "43.39", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, orders(orderWith(t, test.changes...), empty), func(t *testing.T, executor integrations.Executor, _ *shop) {
				order := onlyOrder(t, read(t, executor, "orders", "", past))
				assert.Equal(t, test.total, order.GetTotal())
				require.Len(t, order.GetLines(), 1)
				assert.Equal(t, test.quantity, order.GetLines()[0].GetQuantity())
			})
		})
	}
}

func TestCreditMemosAreReadTenOrdersAtATimeAndPaged(t *testing.T) {
	var rows list
	for id := 101; id <= 112; id++ {
		rows = append(rows, json.RawMessage(orderWith(t, jsontest.Replace("/entity_id", id), jsontest.Add("/base_total_refunded", 2))))
	}
	withGiftCard := func(id, order int) object {
		made := memo(id, order, 2, 1, "2026-01-11 00:00:00")
		made["extension_attributes"] = object{"base_gift_cards_amount": 1}
		return made
	}
	answer := func(req *http.Request) reply {
		query := req.URL.Query()
		if !strings.HasSuffix(req.URL.Path, "/creditmemos") {
			return found(len(rows), rows...)
		}
		first, _ := strconv.Atoi(query.Get("searchCriteria[filterGroups][0][filters][0][value]"))
		if from := after(query); from != 0 {
			return found(1, withGiftCard(from+1000, first))
		}
		return found(2, withGiftCard(first, first))
	}
	memosOf := func(first, last int, past ...string) []string {
		var all []string
		for id := first; id <= last; id++ {
			all = append(all, fmt.Sprintf("0: order_id eq %d", id))
		}
		return append(all, past...)
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *shop) {
		operations := read(t, executor, "orders", "", past).GetOperations()
		require.Len(t, operations, 12)
		for i, operation := range operations {
			id := 101 + i
			var want []*v1.OrderRefund
			// The store above has memos of the first order of each request only.
			if id == 101 || id == 111 {
				want = []*v1.OrderRefund{
					{ExternalId: strconv.Itoa(id), OccurredAt: "2026-01-11T00:00:00Z", Total: "2"},
					{ExternalId: strconv.Itoa(id + 1000), OccurredAt: "2026-01-11T00:00:00Z", Total: "2"},
				}
			}
			order := operation.GetEvent().GetOrder()
			assert.Equal(t, strconv.Itoa(id), order.GetExternalId())
			assert.Empty(t, cmp.Diff(want, order.GetRefunds(), protocmp.Transform()), id)
		}
		var asked [][]string
		for _, query := range s.queries {
			asked = append(asked, filters(query))
			assert.Equal(t, "entity_id", query.Get("searchCriteria[sortOrders][0][field]"))
			assert.Equal(t, "ASC", query.Get("searchCriteria[sortOrders][0][direction]"))
		}
		assert.Equal(t, [][]string{
			{"0: created_at lt 20261201000000"},
			memosOf(101, 110), memosOf(101, 110, "1: entity_id gt 101"),
			memosOf(111, 112), memosOf(111, 112, "1: entity_id gt 111"),
		}, asked)
	})
}

func TestRowsOutOfOrderFailThePage(t *testing.T) {
	second := orderWith(t, jsontest.Replace("/entity_id", 99))
	refunded := orderWith(t, jsontest.Add("/base_total_refunded", 1))
	const memos = `{"items":[{"entity_id":5,"order_id":100},{"entity_id":4,"order_id":100}],"total_count":2}`
	for name, test := range map[string]struct {
		answer func(*http.Request) reply
		calls  []string
	}{
		"orders":       {fixed(found(2, json.RawMessage(sampleOrder), json.RawMessage(second))), []string{"/orders"}},
		"credit memos": {orders(refunded, memos), []string{"/orders", "/creditmemos"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.answer, func(t *testing.T, executor integrations.Executor, s *shop) {
				_, err := executor.ReadImportPage(t.Context(), readRequest("orders", "", past))
				// The executor keeps the adapter's own error to itself, so the last call shows what it gave up on.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.calls, s.calls)
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsSkipped(t *testing.T) {
	order := orderWith(t, jsontest.Replace("/base_currency_code", "points"))
	each(t, orders(order, empty), func(t *testing.T, executor integrations.Executor, _ *shop) {
		operations := read(t, executor, "orders", "", past).GetOperations()
		require.Len(t, operations, 1)
		assert.Equal(t, "100", operations[0].GetSkipped().GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, operations[0].GetSkipped().GetReason())
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(magento.New(&http.Client{Transport: &shop{answer: fixed(reply{body: empty})}})))
	integrationstest.SettingsVersions(t, registry, magento.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: magento.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, "example.com/shop", report.GetAccountId())
		})
}

func TestAPageWithoutItsItemsIsNotTheEnd(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		each(t, fixed(reply{body: `{"total_count":0}`}), func(t *testing.T, executor integrations.Executor, _ *shop) {
			page := read(t, executor, "customers", "", nil)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, page.GetIssue().GetKind())
			assert.False(t, page.GetComplete())
		})
	})
	t.Run("empty", func(t *testing.T) {
		each(t, fixed(reply{body: empty}), func(t *testing.T, executor integrations.Executor, _ *shop) {
			page := read(t, executor, "customers", "", nil)
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
		})
	})
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: magento.ID, SettingsVersion: 1, Id: "example.com/other", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "customers", SyncMode: "all"})
			return page.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *shop) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}
