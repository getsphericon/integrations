package square_test

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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
	"github.com/getsphericon/integrations/providers/square"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

var (
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/payment.json
	samplePayment string
	//go:embed testdata/customer.json
	sampleCustomer string
	//go:embed testdata/webhook.json
	sampleWebhook string
)

const (
	merchantID = "6SSW7HV8K2ST5"
	locationID = "057P5VYJ4A5X1"
	orderID    = "CAISENgvlJ6jLWAzERDzjyHVybY"
	customerID = "JDKYHBWT1D4F8MFH63DBMEN8Y4"
	address    = "https://example.com/hook"
	key        = "a-signature-key"
)

// The calls of the routes that more than one test names.
const (
	getMerchant     = "GET /v2/merchants/me"
	getLocations    = "GET /v2/locations"
	getCustomers    = "GET /v2/customers"
	searchCustomers = "POST /v2/customers/search"
	readBuyers      = "POST /v2/customers/bulk-retrieve"
	searchOrders    = "POST /v2/orders/search"
	readOrders      = "POST /v2/orders/batch-retrieve"
	getOrder        = "GET /v2/orders/" + orderID
	getPayment      = "GET /v2/payments/PAY1"
)

var credentials = map[string]string{"accessToken": "example-token"}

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

// api answers "METHOD /path" with the routes, and keeps what it was asked: a call, its query and its body have the same
// index.
type api struct {
	host    string
	routes  map[string]reply
	answer  func(req *http.Request) (reply, bool)
	calls   []string
	queries []url.Values
	bodies  []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	call, body := req.Method+" "+req.URL.Path, ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
		req.Body = io.NopCloser(strings.NewReader(body))
	}
	expected := req.URL.Scheme == "https" && req.URL.Host == s.host && req.Header.Get("Authorization") == "Bearer example-token" &&
		req.Header.Get("Square-Version") != ""
	if !expected {
		call = "unexpected " + req.Method + " " + req.URL.Host
	}
	s.calls = append(s.calls, call)
	s.queries = append(s.queries, req.URL.Query())
	s.bodies = append(s.bodies, body)
	if !expected {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	r, found := reply{}, false
	if s.answer != nil {
		r, found = s.answer(req)
	}
	if !found {
		r, found = s.routes[call]
	}
	if !found {
		r = reply{status: 404, body: `{"errors":[{"code":"NOT_FOUND","detail":"secret detail"}]}`}
	}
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

// one is an answer with a document under its name.
func one(name, document string) reply {
	return reply{body: jsontest.Of(object{name: json.RawMessage(document)})}
}

// many is an answer with a list of documents under its name.
func many(name string, documents ...string) reply {
	rows := lo.Map(documents, func(document string, _ int) json.RawMessage { return json.RawMessage(document) })
	return reply{body: jsontest.Of(object{name: rows})}
}

// buyers is the answer to a read of customers by their ids.
func buyers(responses object) reply { return reply{body: jsontest.Of(object{"responses": responses})} }

// buyer is a customer among buyers.
func buyer(document string) object { return object{"customer": json.RawMessage(document)} }

// shop is a seller with one location, one paid order and its buyer.
func shop(order string, extra map[string]reply) *api {
	routes := map[string]reply{
		getMerchant:     {body: jsontest.Of(object{"merchant": object{"id": merchantID, "country": "US"}})},
		getLocations:    {body: jsontest.Of(object{"locations": list{object{"id": locationID}}})},
		searchOrders:    many("orders", order),
		getOrder:        one("order", order),
		getPayment:      one("payment", samplePayment),
		readBuyers:      buyers(object{customerID: buyer(sampleCustomer)}),
		readOrders:      many("orders", sampleOrder),
		getCustomers:    many("customers", sampleCustomer),
		searchCustomers: many("customers", sampleCustomer),
	}
	maps.Copy(routes, extra)
	return &api{host: "connect.squareup.com", routes: routes}
}

// each runs a test against the adapter embedded and over gRPC, with a seller of its own.
func each(t *testing.T, make func() *api, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := make()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(square.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func plain() *api { return shop(sampleOrder, nil) }

// with makes a seller with the sample order and these routes over the usual ones.
func with(routes map[string]reply) func() *api {
	return func() *api { return shop(sampleOrder, routes) }
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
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
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	require.NoError(t, err)
	return page
}

var (
	past    = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}
	changes = &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"}
	// streams are the import streams, each with the window of a whole read.
	streams = map[string]*v1.ImportReadWindow{"customers": nil, "orders": past}
)

// changePeriod is the window of changes as a search asks for it.
func changePeriod() object {
	return object{"start_at": "2026-12-01T09:59:59Z", "end_at": "2026-12-01T11:00:01Z"}
}

// orderSearch is a search of the orders of the one location by the time in field.
func orderSearch(field string, times object) string {
	return jsontest.Of(object{"location_ids": list{locationID}, "limit": 10, "query": object{
		"filter": object{"date_time_filter": object{field: times}},
		"sort":   object{"sort_field": strings.ToUpper(field), "sort_order": "ASC"},
	}})
}

func TestTheMerchantIsTheAccount(t *testing.T) {
	for name, test := range map[string]struct{ host, environment, want string }{
		"production by default": {"connect.squareup.com", "", merchantID},
		"production":            {"connect.squareup.com", "production", merchantID},
		"sandbox":               {"connect.squareupsandbox.com", "sandbox", "sandbox-" + merchantID},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				s := plain()
				s.host = test.host
				return s
			}, func(t *testing.T, executor integrations.Executor, s *api) {
				entered := maps.Clone(credentials)
				if test.environment != "" {
					entered["environment"] = test.environment
				}
				report := check(t, executor, entered)
				assert.Equal(t, test.want, report.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Nil(t, report.GetIssue())
				assert.Equal(t, []string{getMerchant, getLocations, getCustomers}, s.calls)
			})
		})
	}
	for name, wrong := range map[string]map[string]string{
		"no token": {}, "an unknown environment": {"accessToken": "example-token", "environment": "staging"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, wrong)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestAnotherSellersTokenIsRefused(t *testing.T) {
	const refused = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	other := with(map[string]reply{getMerchant: {body: `{"merchant":{"id":"OTHER"}}`}})
	each(t, other, func(t *testing.T, executor integrations.Executor, s *api) {
		for stream, window := range streams {
			page := read(t, executor, stream, "", window)
			assert.Equal(t, refused, page.GetIssue().GetKind(), stream)
			assert.Empty(t, page.GetOperations(), stream)
		}
		assert.Equal(t, refused, resolve(t, executor, "order", orderID).GetIssue().GetKind())
		assert.Equal(t, refused, subscribe(t, executor, true).GetIssue().GetKind())
		// Nothing of the other seller is read.
		assert.Equal(t, slices.Repeat([]string{getMerchant}, 4), s.calls)
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		reply  reply
		want   v1.IssueKind
		access v1.CheckState
	}{
		"refused token": {reply{status: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, unavailable},
		"no permission": {reply{status: 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, unavailable},
		"not found":     {reply{status: 404}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, unknown},
		"bad request":   {reply{status: 400}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, unknown},
		"throttled":     {reply{status: 429}, v1.IssueKind_ISSUE_KIND_THROTTLED, unknown},
		"redirect":      {reply{status: 302}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, unknown},
		"server error":  {reply{status: 500}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, unknown},
		"not JSON":      {reply{body: `<html>Back soon</html>`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, unknown},
		"no answer":     {reply{failure: io.ErrUnexpectedEOF}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			broken := func() *api {
				return &api{host: "connect.squareup.com", answer: func(*http.Request) (reply, bool) { return test.reply, true }}
			}
			each(t, broken, func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, credentials)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Equal(t, test.access, report.GetAccess())
				assert.Empty(t, report.GetAccountId())
				for stream, window := range streams {
					page := read(t, executor, stream, "", window)
					assert.Equal(t, test.want, page.GetIssue().GetKind(), stream)
					assert.False(t, page.GetComplete(), stream)
					assert.Empty(t, page.GetOperations(), stream)
				}
				// One call each: no redirect is followed with the token.
				assert.Equal(t, slices.Repeat([]string{getMerchant}, 3), s.calls)
			})
		})
	}
}

// imported are the operations of a page that holds this customer.
func imported(customer *v1.Customer) []*v1.ImportOperation {
	return []*v1.ImportOperation{{Effect: &v1.ImportOperation_Customer{Customer: customer}}}
}

func TestCustomers(t *testing.T) {
	// Square holds that the sample opted out, and no opt-in of anyone.
	jane := imported(&v1.Customer{
		ExternalId: customerID, Email: "jane@example.com", Phone: "+14155550100", FirstName: "Jane", LastName: "Doe",
		EmailSubscription: &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED},
	})
	pages := func() *api {
		s := plain()
		s.answer = func(req *http.Request) (reply, bool) {
			if req.URL.Path != "/v2/customers" {
				return reply{}, false
			}
			switch req.URL.Query().Get("cursor") {
			case "":
				return reply{body: jsontest.Of(object{"customers": list{json.RawMessage(sampleCustomer)}, "cursor": "next"})}, true
			case "next":
				return reply{body: `{"customers":[{"id":"C2","phone_number":"+15555550100"}]}`}, true
			case "expired":
				return reply{status: 400, body: `{"errors":[{"code":"INVALID_CURSOR"}]}`}, true
			}
			return reply{status: 500}, true
		}
		return s
	}
	t.Run("page by page", func(t *testing.T) {
		each(t, pages, func(t *testing.T, executor integrations.Executor, s *api) {
			first := read(t, executor, "customers", "", nil)
			assert.Nil(t, first.GetIssue())
			assert.False(t, first.GetComplete())
			assert.Empty(t, cmp.Diff(jane, first.GetOperations(), protocmp.Transform()))
			second := read(t, executor, "customers", string(first.GetCheckpoint()), nil)
			assert.Nil(t, second.GetIssue())
			assert.True(t, second.GetComplete())
			assert.Empty(t, cmp.Diff(imported(&v1.Customer{ExternalId: "C2", Phone: "+15555550100"}), second.GetOperations(), protocmp.Transform()))
			require.Equal(t, []string{getMerchant, getCustomers, getMerchant, getCustomers}, s.calls)
			assert.Equal(t, url.Values{"limit": {"100"}, "sort_field": {"CREATED_AT"}}, s.queries[1])
			assert.Equal(t, url.Values{"limit": {"100"}, "sort_field": {"CREATED_AT"}, "cursor": {"next"}}, s.queries[3])
		})
	})
	t.Run("an expired cursor", func(t *testing.T) {
		each(t, pages, func(t *testing.T, executor integrations.Executor, s *api) {
			again := read(t, executor, "customers", `{"c":"expired"}`, nil)
			assert.Nil(t, again.GetIssue())
			assert.False(t, again.GetComplete())
			assert.Empty(t, again.GetOperations())
			jsontest.Same(t, again.GetCheckpoint(), `{}`)
			assert.Equal(t, []string{getMerchant, getCustomers}, s.calls)
		})
	})
	t.Run("changed in a period", func(t *testing.T) {
		each(t, pages, func(t *testing.T, executor integrations.Executor, s *api) {
			page := read(t, executor, "customers", "", changes)
			assert.Nil(t, page.GetIssue())
			assert.Empty(t, cmp.Diff(jane, page.GetOperations(), protocmp.Transform()))
			require.Equal(t, []string{getMerchant, searchCustomers}, s.calls)
			jsontest.Same(t, []byte(s.bodies[1]), jsontest.Of(object{"limit": 100, "query": object{
				"filter": object{"updated_at": changePeriod()}, "sort": object{"field": "CREATED_AT", "order": "ASC"},
			}}))
		})
	})
}

// orderOf is the one order of a page.
func orderOf(t *testing.T, page *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	require.Nil(t, page.GetIssue())
	require.Len(t, page.GetOperations(), 1)
	order := page.GetOperations()[0].GetEvent().GetOrder()
	require.NotNil(t, order)
	return order
}

// sample is the sample order as the contract has it.
func sample() *v1.Order {
	return &v1.Order{
		ExternalId: orderID, OccurredAt: "2026-03-03T20:25:04Z", UpdatedAt: "2026-03-03T20:25:05Z",
		Currency: "USD", Total: "18.00", Email: "jane@example.com",
		Lines: []*v1.OrderLine{
			{VariantId: "W62UWFY35CWMYGVWK6TWJDNI", Name: "Coffee beans", Quantity: "2", UnitPrice: "5.00"},
			{Quantity: "1", UnitPrice: "8.00"},
		},
	}
}

func TestAPastOrder(t *testing.T) {
	each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", past)
		assert.True(t, page.GetComplete())
		assert.Empty(t, cmp.Diff(sample(), orderOf(t, page), protocmp.Transform()))
		require.Equal(t, []string{getMerchant, getLocations, searchOrders, getPayment, readBuyers}, s.calls)
		jsontest.Same(t, []byte(s.bodies[2]), orderSearch("created_at", object{"end_at": "2026-12-01T00:00:01Z"}))
		jsontest.Same(t, []byte(s.bodies[4]), jsontest.Of(object{"customer_ids": list{customerID}}))
	})
}

func TestWhichOrdersAreReported(t *testing.T) {
	order := func(changes ...jsontest.Change) string { return jsontest.Edit(t, sampleOrder, changes...) }
	paidBy := func(changes ...jsontest.Change) map[string]reply {
		return map[string]reply{getPayment: one("payment", jsontest.Edit(t, samplePayment, changes...))}
	}
	// pickup is the fulfillment of an order that this customer collects.
	pickup := func(customer string) jsontest.Change {
		return jsontest.Add("/fulfillments", list{object{
			"type": "PICKUP", "pickup_details": object{"recipient": object{"customer_id": customer, "email_address": "pickup@example.com"}},
		}})
	}
	nobody := jsontest.Remove("/customer_id")
	noPayment := map[string]reply{getPayment: {status: 404}}
	ofPayment := paidBy(jsontest.Add("/customer_id", customerID))
	for name, test := range map[string]struct {
		order string
		extra map[string]reply
		// email is empty for an order that is not reported.
		email string
		at    string
	}{
		"paid":                        {sampleOrder, nil, "jane@example.com", ""},
		"draft":                       {order(jsontest.Replace("/state", "DRAFT")), nil, "", ""},
		"no tender":                   {order(jsontest.Remove("/tenders")), nil, "", ""},
		"no sale":                     {order(jsontest.Replace("/tenders/0/type", "NO_SALE")), nil, "", ""},
		"only approved":               {sampleOrder, paidBy(jsontest.Replace("/status", "APPROVED")), "", ""},
		"failed":                      {sampleOrder, paidBy(jsontest.Replace("/status", "FAILED")), "", ""},
		"voided tender of no payment": {order(jsontest.Replace("/tenders/0/card_details/status", "VOIDED")), noPayment, "", ""},
		"cash of no payment": {
			order(jsontest.Replace("/tenders/0/type", "CASH"), jsontest.Remove("/tenders/0/card_details")), noPayment, "jane@example.com", "",
		},
		"nobody named":                    {order(nobody), nil, "", ""},
		"customer of the payment":         {order(nobody), ofPayment, "jane@example.com", ""},
		"address given with the payment":  {order(nobody), paidBy(jsontest.Add("/buyer_email_address", "buyer@example.com")), "buyer@example.com", ""},
		"another who collects the pickup": {order(nobody, pickup("OTHER")), nil, "", ""},
		"the customer collects the pickup": {
			order(pickup(customerID)), map[string]reply{readBuyers: buyers(object{customerID: buyer(`{}`)})}, "pickup@example.com", "",
		},
		"the payment's customer, the order's having no address": {
			order(jsontest.Replace("/customer_id", "BARE")),
			map[string]reply{getPayment: ofPayment[getPayment], readBuyers: buyers(object{"BARE": buyer(`{}`), customerID: buyer(sampleCustomer)})},
			"jane@example.com", "",
		},
		"recipient of a shipment": {
			order(nobody, jsontest.Add("/fulfillments", list{object{
				"type": "SHIPMENT", "shipment_details": object{"recipient": object{"email_address": "gift@example.com"}},
			}})), nil, "", "",
		},
		"customer deleted": {
			sampleOrder, map[string]reply{readBuyers: buyers(object{customerID: object{"errors": list{object{"code": "NOT_FOUND"}}}})}, "", "",
		},
		// The order changed once more after it was closed.
		"cancelled after payment": {
			order(jsontest.Replace("/state", "CANCELED"), jsontest.Replace("/updated_at", "2026-03-04T09:00:00.000Z")), nil, "jane@example.com", "2026-03-03T20:25:05Z",
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return shop(test.order, test.extra) }, func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				require.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				if test.email == "" {
					assert.Empty(t, page.GetOperations())
					return
				}
				order := orderOf(t, page)
				assert.Equal(t, test.email, order.GetEmail())
				assert.Equal(t, test.at, order.GetCancelledAt())
			})
		})
	}
}

// refunded are the routes of the sample payment with a refund that was made and one that was rejected.
func refunded(t *testing.T) map[string]reply {
	t.Helper()
	return map[string]reply{
		getPayment: one("payment", jsontest.Edit(t, samplePayment, jsontest.Add("/refund_ids", list{"PAY1_R1", "PAY1_R2"}))),
		"GET /v2/refunds/PAY1_R1": {body: `{"refund":{"id":"PAY1_R1","status":"COMPLETED","amount_money":{"amount":500,"currency":"USD"},
			"created_at":"2026-03-05T10:00:00Z","updated_at":"2026-03-05T10:00:01Z","reason":"words typed"}}`},
		"GET /v2/refunds/PAY1_R2": {body: `{"refund":{"id":"PAY1_R2","status":"REJECTED","amount_money":{"amount":100,"currency":"USD"},
			"created_at":"2026-03-05T10:00:00Z"}}`},
	}
}

func assertRefunded(t *testing.T, order *v1.Order) {
	t.Helper()
	want := sample()
	want.UpdatedAt = "2026-03-05T10:00:01Z"
	want.Refunds = []*v1.OrderRefund{{ExternalId: "PAY1_R1", OccurredAt: "2026-03-05T10:00:00Z", Total: "5.00"}}
	assert.Empty(t, cmp.Diff(want, order, protocmp.Transform()))
}

// resolved is the one order that a reference is resolved to.
func resolved(t *testing.T, executor integrations.Executor, kind, id string) *v1.Order {
	t.Helper()
	items := resolve(t, executor, kind, id).GetOperations().GetItems()
	require.Len(t, items, 1)
	order := items[0].GetOrder()
	require.NotNil(t, order)
	return order
}

func TestARefundLaterOn(t *testing.T) {
	// The order Square makes for a refund.
	returned := jsontest.Of(object{
		"id": "RET1", "location_id": locationID, "state": "COMPLETED", "created_at": "2026-03-05T10:00:00Z", "updated_at": "2026-03-05T10:00:00Z",
		"returns": list{object{"source_order_id": orderID}},
	})
	routes := refunded(t)
	routes[searchOrders], routes["GET /v2/orders/RET1"] = many("orders", returned), one("order", returned)
	t.Run("a read of changes", func(t *testing.T) {
		each(t, with(routes), func(t *testing.T, executor integrations.Executor, s *api) {
			assertRefunded(t, orderOf(t, read(t, executor, "orders", "", changes)))
			require.Contains(t, s.calls, readOrders)
			jsontest.Same(t, []byte(s.bodies[slices.Index(s.calls, readOrders)]), jsontest.Of(object{"order_ids": list{orderID}}))
		})
	})
	t.Run("a backfill, which reads the order itself", func(t *testing.T) {
		each(t, with(routes), func(t *testing.T, executor integrations.Executor, s *api) {
			page := read(t, executor, "orders", "", past)
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
			assert.Empty(t, page.GetOperations())
			assert.NotContains(t, s.calls, readOrders)
		})
	})
	for name, reference := range map[string]struct{ kind, id string }{
		"an event of the return": {"order", "RET1"}, "an event of the payment": {"payment", "PAY1"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(routes), func(t *testing.T, executor integrations.Executor, _ *api) {
				assertRefunded(t, resolved(t, executor, reference.kind, reference.id))
			})
		})
	}
}

// search is the part of a search of orders that tells its page.
type search struct {
	Locations []string `json:"location_ids"`
	Cursor    string   `json:"cursor"`
}

func TestOrdersOfManyLocationsAndPages(t *testing.T) {
	first, rest := []string{"LA", "LB", "LC", "LD", "LE", "LF", "LG", "LH", "LI", "LJ"}, []string{"LK", "LL"}
	crowded := func() *api {
		s := plain()
		locations := list{}
		for _, id := range slices.Concat([]string{"LB", "LA"}, first[2:], rest) {
			locations = append(locations, object{"id": id})
		}
		s.routes[getLocations] = reply{body: jsontest.Of(object{"locations": locations})}
		s.answer = func(req *http.Request) (reply, bool) {
			if req.URL.Path != "/v2/orders/search" {
				return reply{}, false
			}
			var asked search
			if err := json.NewDecoder(req.Body).Decode(&asked); err != nil {
				return reply{status: 500}, true
			}
			switch {
			case asked.Cursor == "expired":
				return reply{status: 400}, true
			case asked.Cursor == "" && slices.Contains(asked.Locations, "LA"):
				return reply{body: `{"orders":[],"cursor":"more"}`}, true
			}
			return reply{body: `{}`}, true
		}
		return s
	}
	t.Run("read to the end", func(t *testing.T) {
		each(t, crowded, func(t *testing.T, executor integrations.Executor, s *api) {
			var checkpoint string
			var searched []search
			var complete bool
			for range 6 {
				page := read(t, executor, "orders", checkpoint, changes)
				require.Nil(t, page.GetIssue())
				require.Equal(t, searchOrders, s.calls[len(s.calls)-1])
				var asked search
				require.NoError(t, json.Unmarshal([]byte(s.bodies[len(s.bodies)-1]), &asked))
				searched = append(searched, asked)
				if complete = page.GetComplete(); complete {
					break
				}
				checkpoint = string(page.GetCheckpoint())
			}
			assert.True(t, complete)
			assert.Equal(t, []search{{first, ""}, {first, "more"}, {rest, ""}}, searched)
		})
	})
	t.Run("an expired cursor", func(t *testing.T) {
		each(t, crowded, func(t *testing.T, executor integrations.Executor, s *api) {
			again := read(t, executor, "orders", `{"l":["LK","LL"],"c":"expired"}`, changes)
			assert.Nil(t, again.GetIssue())
			assert.False(t, again.GetComplete())
			assert.Empty(t, again.GetOperations())
			jsontest.Same(t, again.GetCheckpoint(), jsontest.Of(object{"l": first}))
			assert.Equal(t, []string{getMerchant, getLocations, searchOrders}, s.calls)
		})
	})
}

// orderIn is the sample order in another currency.
func orderIn(t *testing.T, currency string) string {
	t.Helper()
	return jsontest.Edit(t, sampleOrder,
		jsontest.Replace("/total_money/currency", currency), jsontest.Replace("/tenders/0/amount_money/currency", currency),
		jsontest.Replace("/line_items/0/base_price_money/currency", currency), jsontest.Replace("/line_items/1/base_price_money/currency", currency))
}

func TestAmountsOfOtherCurrencies(t *testing.T) {
	for currency, want := range map[string]struct{ total, price string }{
		"JPY": {"1800", "500"}, "KWD": {"1.800", "0.500"}, "GBP": {"18.00", "5.00"},
	} {
		t.Run(currency, func(t *testing.T) {
			sold := orderIn(t, currency)
			each(t, func() *api { return shop(sold, nil) }, func(t *testing.T, executor integrations.Executor, _ *api) {
				order := orderOf(t, read(t, executor, "orders", "", past))
				assert.Equal(t, currency, order.GetCurrency())
				assert.Equal(t, want.total, order.GetTotal())
				require.Len(t, order.GetLines(), 2)
				assert.Equal(t, want.price, order.GetLines()[0].GetUnitPrice())
			})
		})
	}
}

func TestAnUnknownCurrencyIsSkipped(t *testing.T) {
	sold := orderIn(t, "ZZZ")
	each(t, func() *api { return shop(sold, nil) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", past)
		assert.Nil(t, page.GetIssue())
		require.Len(t, page.GetOperations(), 1)
		skipped := page.GetOperations()[0].GetSkipped()
		assert.Equal(t, orderID, skipped.GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, skipped.GetReason())
	})
}

func sign(key, url, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(url + body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return deliverTo(t, executor, map[string]string{"signatureKey": key}, signature, body)
}

// deliverTo delivers to a source with these settings.
func deliverTo(t *testing.T, executor integrations.Executor, settings map[string]string, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	result, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: settings,
		Headers:  []*v1.CallbackHeader{{Name: "x-square-hmacsha256-signature", Values: [][]byte{[]byte(signature)}}},
	})
	require.NoError(t, err)
	return result
}

// received are the events of a genuine delivery.
func received(t *testing.T, executor integrations.Executor, body string) *v1.BusinessEvents {
	t.Helper()
	result := deliver(t, executor, sign(key, address, body), body)
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, result.GetOutcome())
	return result.GetBusinessEvents()
}

// event is a delivery of this type about what content holds.
func event(kind string, content object) string {
	return jsontest.Of(object{"merchant_id": merchantID, "type": kind, "event_id": "e1", "data": object{"id": "D1", "object": content}})
}

func TestACallbackNamesItsRecord(t *testing.T) {
	const sampleEvent = "bc316346-6691-4243-88ed-6d651a0d0c47"
	for name, test := range map[string]struct{ body, kind, id, delivery string }{
		"the sample":          {sampleWebhook, "payment", "PAY1", sampleEvent},
		"an order made":       {event("order.created", object{"order_created": object{"order_id": "O1"}}), "order", "O1", "e1"},
		"an order changed":    {event("order.updated", object{"order_updated": object{"order_id": "O2"}}), "order", "O2", "e1"},
		"a completed payment": {event("payment.created", object{"payment": object{"id": "P1", "status": "COMPLETED"}}), "payment", "P1", "e1"},
		"a completed refund": {
			event("refund.updated", object{"refund": object{"id": "R1", "payment_id": "P2", "status": "COMPLETED"}}), "payment", "P2", "e1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
				want := []*v1.NotificationReference{{Kind: test.kind, Id: test.id, DeliveryId: test.delivery, Facts: []byte(merchantID)}}
				// The same event delivered again is the same delivery.
				for range 2 {
					assert.Empty(t, cmp.Diff(want, received(t, executor, test.body).GetNotificationReferences(), protocmp.Transform()))
				}
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestCallbacksThatAreIgnored(t *testing.T) {
	for name, test := range map[string]struct{ body, reason string }{
		"a payment only approved": {event("payment.updated", object{"payment": object{"id": "P1", "status": "APPROVED"}}), "payment is not completed"},
		"a pending refund":        {event("refund.created", object{"refund": object{"payment_id": "P2", "status": "PENDING"}}), "refund is not completed"},
		"a refund of no payment":  {event("refund.updated", object{"refund": object{"status": "COMPLETED"}}), "linked to no payment"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
				events := received(t, executor, test.body)
				assert.Equal(t, "e1", events.GetDeliveryId())
				assert.Empty(t, events.GetNotificationReferences())
				require.Len(t, events.GetOperations(), 1)
				assert.Contains(t, events.GetOperations()[0].GetIgnore().GetReason(), test.reason)
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestCallbacksThatAreNotTaken(t *testing.T) {
	const unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	another := event("customer.created", object{})
	noPayment := event("payment.updated", object{"payment": object{"status": "COMPLETED"}})
	for name, test := range map[string]struct {
		signature, body string
		want            v1.CallbackOutcome
	}{
		"forged":        {sign(key, address, "other"), sampleWebhook, unauthentic},
		"other address": {sign(key, "https://example.com/other", sampleWebhook), sampleWebhook, unauthentic},
		"no signature":  {"", sampleWebhook, unauthentic},
		"another event": {sign(key, address, another), another, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"no payment":    {sign(key, address, noPayment), noPayment, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"not JSON":      {sign(key, address, "sale"), "sale", v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
				got := deliver(t, executor, test.signature, test.body)
				assert.Equal(t, test.want, got.GetOutcome())
				assert.Nil(t, got.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestASourceWithoutAKeyTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty key": {"signatureKey": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
				// Anyone can sign with an empty key.
				got := deliverTo(t, executor, settings, sign("", address, sampleWebhook), sampleWebhook)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, got.GetOutcome())
				assert.Nil(t, got.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

// resolveOf resolves a reference to a record of this seller.
func resolveOf(t *testing.T, executor integrations.Executor, seller, kind, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	result, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: kind, Id: id, DeliveryId: "e1", Facts: []byte(seller)},
	})
	require.NoError(t, err)
	return result
}

func resolve(t *testing.T, executor integrations.Executor, kind, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	return resolveOf(t, executor, merchantID, kind, id)
}

func TestResolving(t *testing.T) {
	for name, reference := range map[string]struct{ kind, id string }{"by the payment": {"payment", "PAY1"}, "by the order": {"order", orderID}} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
				// The import gives the same order.
				assert.Empty(t, cmp.Diff(sample(), resolved(t, executor, reference.kind, reference.id), protocmp.Transform()))
			})
		})
	}
	t.Run("missing", func(t *testing.T) {
		each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
			got := resolve(t, executor, "order", "missing")
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, got.GetIgnored())
			assert.Equal(t, []string{getMerchant, "GET /v2/orders/missing"}, s.calls)
		})
	})
	t.Run("another seller", func(t *testing.T) {
		each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
			got := resolveOf(t, executor, "OTHER", "order", orderID)
			assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED, got.GetIgnored())
			assert.Empty(t, s.calls)
		})
	})
	t.Run("unpaid", func(t *testing.T) {
		each(t, with(map[string]reply{getPayment: {body: `{"payment":{"id":"PAY1","status":"CANCELED"}}`}}), func(t *testing.T, executor integrations.Executor, _ *api) {
			items := resolve(t, executor, "order", orderID).GetOperations().GetItems()
			require.Len(t, items, 1)
			assert.Contains(t, items[0].GetIgnore().GetReason(), "not paid")
		})
	})
	t.Run("throttled", func(t *testing.T) {
		each(t, with(map[string]reply{getPayment: {status: 429}}), func(t *testing.T, executor integrations.Executor, _ *api) {
			got := resolve(t, executor, "order", orderID)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, got.GetIssue().GetKind())
			assert.Nil(t, got.GetResult())
		})
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
	})
	require.NoError(t, err)
	return response
}

const hooks = "/v2/webhooks/subscriptions"

func TestSubscription(t *testing.T) {
	settings := map[string]string{"signatureKey": key}
	wanted := object{
		"name": "Sphericon", "enabled": true, "notification_url": address, "api_version": "2026-12-16",
		"event_types": list{"order.created", "order.updated", "payment.created", "payment.updated", "refund.created", "refund.updated"},
	}
	t.Run("first", func(t *testing.T) {
		each(t, with(map[string]reply{
			"GET " + hooks:  {body: `{}`},
			"POST " + hooks: {body: jsontest.Of(object{"subscription": object{"id": "wbhk_new", "signature_key": key}})},
		}), func(t *testing.T, executor integrations.Executor, s *api) {
			got := subscribe(t, executor, true)
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, settings, got.GetVerificationSettings())
			require.Equal(t, []string{getMerchant, "GET " + hooks, "POST " + hooks}, s.calls)
			// A disabled one would be made a second time if it were not listed.
			assert.Equal(t, url.Values{"include_disabled": {"true"}, "limit": {"100"}}, s.queries[1])
			var made struct {
				Key          string `json:"idempotency_key"`
				Subscription json.RawMessage
			}
			require.NoError(t, json.Unmarshal([]byte(s.bodies[2]), &made))
			assert.NotEmpty(t, made.Key)
			jsontest.Same(t, made.Subscription, jsontest.Of(wanted))
		})
	})

	existing := map[string]reply{
		"GET " + hooks: {body: jsontest.Of(object{"subscriptions": list{
			object{"id": "wbhk_1", "enabled": false, "notification_url": address}, object{"id": "wbhk_2", "notification_url": address},
			object{"id": "wbhk_3", "notification_url": "https://example.com/other"},
		}})},
		"GET " + hooks + "/wbhk_1":    {body: jsontest.Of(object{"subscription": object{"id": "wbhk_1", "signature_key": key}})},
		"PUT " + hooks + "/wbhk_1":    {body: `{}`},
		"DELETE " + hooks + "/wbhk_1": {body: `{}`},
		"DELETE " + hooks + "/wbhk_2": {body: `{}`},
	}
	t.Run("again", func(t *testing.T) {
		each(t, with(existing), func(t *testing.T, executor integrations.Executor, s *api) {
			got := subscribe(t, executor, true)
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, settings, got.GetVerificationSettings())
			require.Equal(t, []string{
				getMerchant, "GET " + hooks, "GET " + hooks + "/wbhk_1", "PUT " + hooks + "/wbhk_1", "DELETE " + hooks + "/wbhk_2",
			}, s.calls)
			jsontest.Same(t, []byte(s.bodies[3]), jsontest.Of(object{"subscription": wanted}))
		})
	})
	t.Run("released", func(t *testing.T) {
		each(t, with(existing), func(t *testing.T, executor integrations.Executor, s *api) {
			assert.Nil(t, subscribe(t, executor, false).GetIssue())
			assert.Equal(t, []string{getMerchant, "GET " + hooks, "DELETE " + hooks + "/wbhk_2", "DELETE " + hooks + "/wbhk_1"}, s.calls)
		})
	})
	t.Run("the key beside a webhook that stays", func(t *testing.T) {
		kept := maps.Clone(existing)
		kept["DELETE "+hooks+"/wbhk_2"] = reply{status: 400}
		each(t, with(kept), func(t *testing.T, executor integrations.Executor, _ *api) {
			got := subscribe(t, executor, true)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, got.GetIssue().GetKind())
			assert.Equal(t, settings, got.GetVerificationSettings())
		})
	})
	t.Run("address refused", func(t *testing.T) {
		each(t, with(map[string]reply{
			"GET " + hooks: {body: `{}`}, "POST " + hooks: {status: 400, body: `{"errors":[{"detail":"secret detail"}]}`},
		}), func(t *testing.T, executor integrations.Executor, _ *api) {
			got := subscribe(t, executor, true)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, got.GetIssue().GetKind())
			assert.Empty(t, got.GetVerificationSettings())
		})
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(square.New(&http.Client{Transport: plain()})))
	integrationstest.SettingsVersions(t, registry, square.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: square.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, merchantID, report.GetAccountId())
		})
}

func TestAnExchange(t *testing.T) {
	const at = "2026-03-05T10:00:00Z"
	dollars := func(cents int) object { return object{"amount": cents, "currency": "USD"} }
	// An exchange returns the 18.00 order and sells a 25.00 item, for which the net is paid or not.
	exchange := func(net int) func() *api {
		order := jsontest.Of(object{
			"id": "EX1", "customer_id": customerID, "state": "COMPLETED", "created_at": at, "updated_at": at,
			"total_money": dollars(2500), "net_amounts": object{"total_money": dollars(net)},
			"line_items": list{object{"name": "Grinder", "item_type": "ITEM", "quantity": "1", "catalog_object_id": "V", "base_price_money": dollars(2500)}},
			"tenders":    list{object{"id": "PAY2", "type": "CARD", "payment_id": "PAY2", "created_at": at}},
			"returns":    list{object{"source_order_id": orderID}},
		})
		payment := jsontest.Of(object{"id": "PAY2", "status": "COMPLETED", "order_id": "EX1", "created_at": at})
		return func() *api { return shop(order, map[string]reply{"GET /v2/payments/PAY2": one("payment", payment)}) }
	}
	t.Run("for more", func(t *testing.T) {
		each(t, exchange(700), func(t *testing.T, executor integrations.Executor, _ *api) {
			page := read(t, executor, "orders", "", changes)
			assert.Nil(t, page.GetIssue())
			require.Len(t, page.GetOperations(), 2)
			// Its lines would claim more than was paid.
			sold := &v1.Order{ExternalId: "EX1", OccurredAt: at, UpdatedAt: at, Currency: "USD", Total: "7.00", Email: "jane@example.com"}
			assert.Empty(t, cmp.Diff(sold, page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
			assert.Empty(t, cmp.Diff(sample(), page.GetOperations()[1].GetEvent().GetOrder(), protocmp.Transform()))
		})
	})
	for name, net := range map[string]int{"for as much": 0, "for less": -600} {
		t.Run(name, func(t *testing.T) {
			each(t, exchange(net), func(t *testing.T, executor integrations.Executor, s *api) {
				assert.Empty(t, cmp.Diff(sample(), orderOf(t, read(t, executor, "orders", "", changes)), protocmp.Transform()))
				assert.NotContains(t, s.calls, "GET /v2/payments/PAY2")
			})
		})
	}
}

func TestAPageReadsEachRecordOnce(t *testing.T) {
	var returns, sold, want []string
	for i := range 10 {
		id := fmt.Sprintf("S%d", i)
		returns = append(returns, jsontest.Of(object{"id": fmt.Sprintf("R%d", i), "returns": list{object{"source_order_id": id}}}))
		sold = append(sold, jsontest.Edit(t, sampleOrder, jsontest.Replace("/id", id)))
		want = append(want, id)
	}
	routes := map[string]reply{searchOrders: many("orders", returns...), readOrders: many("orders", sold...)}
	each(t, with(routes), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", changes)
		assert.Nil(t, page.GetIssue())
		got := lo.Map(page.GetOperations(), func(operation *v1.ImportOperation, _ int) string {
			return operation.GetEvent().GetOrder().GetExternalId()
		})
		assert.Equal(t, want, got)
		// The orders have one payment and one buyer between them.
		require.Equal(t, []string{getMerchant, getLocations, searchOrders, readOrders, getPayment, readBuyers}, s.calls)
		jsontest.Same(t, []byte(s.bodies[2]), orderSearch("updated_at", changePeriod()))
		jsontest.Same(t, []byte(s.bodies[3]), jsontest.Of(object{"order_ids": want}))
	})
}

func TestABuyerSquareHasNotAddedYet(t *testing.T) {
	anonymous := jsontest.Edit(t, sampleOrder, jsontest.Remove("/customer_id"))
	for name, test := range map[string]struct {
		age    time.Duration
		issue  v1.IssueKind
		reason string
	}{
		"just paid":    {time.Minute, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, ""},
		"paid earlier": {time.Hour, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, "no email address"},
	} {
		t.Run(name, func(t *testing.T) {
			payment := jsontest.Of(object{
				"id": "PAY1", "status": "COMPLETED", "order_id": orderID, "created_at": time.Now().Add(-test.age).UTC().Format(time.RFC3339),
			})
			routes := map[string]reply{getPayment: one("payment", payment)}
			each(t, func() *api { return shop(anonymous, routes) }, func(t *testing.T, executor integrations.Executor, _ *api) {
				got := resolve(t, executor, "payment", "PAY1")
				assert.Equal(t, test.issue, got.GetIssue().GetKind())
				if test.reason == "" {
					assert.Nil(t, got.GetResult())
					return
				}
				items := got.GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.Contains(t, items[0].GetIgnore().GetReason(), test.reason)
			})
		})
	}
}

// Square leaves an empty list out, so an answer with neither records nor a cursor ends the read.
func TestAnEmptyListIsLeftOut(t *testing.T) {
	empty := with(map[string]reply{getCustomers: {body: `{}`}, searchOrders: {body: `{}`}})
	for stream, calls := range map[string][]string{
		"customers": {getMerchant, getCustomers}, "orders": {getMerchant, getLocations, searchOrders},
	} {
		t.Run(stream, func(t *testing.T) {
			each(t, empty, func(t *testing.T, executor integrations.Executor, s *api) {
				page := read(t, executor, stream, "", streams[stream])
				assert.True(t, page.GetComplete())
				assert.Nil(t, page.GetIssue())
				assert.Empty(t, page.GetOperations())
				assert.Equal(t, calls, s.calls)
			})
		})
	}
}
