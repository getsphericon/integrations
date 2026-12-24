package shopify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/shopify"
	"google.golang.org/protobuf/proto"
)

type transaction struct{ kind, status, amount, currency string }

type refund struct {
	id           string
	transactions []transaction
}

type state struct {
	status, currency, total, cancelled string
	refunds                            []refund
}

func paidState(change func(*state)) state {
	s := state{status: "paid", currency: "USD", total: "30.00"}
	if change != nil {
		change(&s)
	}
	return s
}

func encode(value any) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func orNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// posted is the order as a webhook posts it.
func (s state) posted() string {
	refunds := []any{}
	for _, r := range s.refunds {
		transactions := []any{}
		for _, t := range r.transactions {
			transactions = append(transactions, map[string]any{"kind": t.kind, "status": t.status, "amount": t.amount, "currency": t.currency})
		}
		refunds = append(refunds, map[string]any{"id": json.Number(r.id), "created_at": "2026-12-03T10:00:00-05:00", "transactions": transactions})
	}
	return encode(map[string]any{
		"admin_graphql_api_id": "gid://shopify/Order/42", "processed_at": "2026-12-01T10:00:00-05:00",
		"updated_at": "2026-12-04T10:00:00-05:00", "cancelled_at": orNil(s.cancelled), "currency": s.currency,
		"total_price": s.total, "email": "ada@example.com", "financial_status": s.status, "refunds": refunds,
		"line_items": []any{map[string]any{"product_id": 7, "variant_id": nil, "title": "Notebook", "sku": nil, "quantity": 2, "price": "15.00"}},
	})
}

// shopMoneyOf writes an amount as the Admin API does, without the zeros a webhook keeps.
func shopMoneyOf(value, currency string) map[string]any {
	if strings.Contains(value, ".") {
		value = strings.TrimRight(value, "0")
		if strings.HasSuffix(value, ".") {
			value += "0"
		}
	}
	return map[string]any{"shopMoney": map[string]any{"amount": value, "currencyCode": currency}}
}

// node is the order as the Admin API answers it.
func (s state) node() map[string]any {
	refunds := []any{}
	for _, r := range slices.Backward(s.refunds) {
		transactions := []any{}
		for _, t := range r.transactions {
			transactions = append(transactions, map[string]any{"kind": strings.ToUpper(t.kind), "status": strings.ToUpper(t.status), "amountSet": shopMoneyOf(t.amount, s.currency)})
		}
		refunds = append(refunds, map[string]any{"id": "gid://shopify/Refund/" + r.id, "createdAt": "2026-12-03T15:00:00Z",
			"transactions": map[string]any{"nodes": transactions, "pageInfo": map[string]any{}}})
	}
	return map[string]any{
		"id": "gid://shopify/Order/42", "processedAt": "2026-12-01T15:00:00Z", "updatedAt": "2026-12-04T15:00:00Z",
		"cancelledAt": orNil(s.cancelled), "email": "ada@example.com", "displayFinancialStatus": strings.ToUpper(s.status),
		"totalPriceSet": shopMoneyOf(s.total, s.currency), "refunds": refunds,
		"lineItems": map[string]any{"nodes": []any{map[string]any{"product": map[string]any{"id": "gid://shopify/Product/7"}, "variant": nil,
			"title": "Notebook", "sku": nil, "quantity": 2, "originalUnitPriceSet": shopMoneyOf("15.00", s.currency)}},
			"pageInfo": map[string]any{}},
	}
}

// readStream returns what the import makes of a page of a stream.
func readStream(t *testing.T, mode, stream, syncMode string, answer func(query string, variables map[string]any) any) []*v1.ImportOperation {
	t.Helper()
	client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		body := encode(map[string]any{"data": answer(request.Query, request.Variables)})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	registry := integrations.NewRegistry()
	if err := registry.Register(shopify.New(client)); err != nil {
		t.Fatal(err)
	}
	var executor integrations.ImportStreamReader = registry
	if mode == "grpc" {
		executor = integrationstest.Remote(t, registry).(integrations.ImportStreamReader)
	}
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: shopify.ID, SettingsVersion: 1, AccountId: "fixture.myshopify.com", StreamId: stream, SyncMode: syncMode,
		Oauth:  &v1.OAuthConnection{Account: "fixture.myshopify.com", AccessToken: "fixture-access"},
		Window: &v1.ImportReadWindow{OccurredBefore: "2027-01-01T00:00:00Z"},
	})
	if err != nil || page.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		t.Fatalf("page = %v, %v", page, err)
	}
	return page.GetOperations()
}

func readOrders(t *testing.T, mode string, answer func(query string, variables map[string]any) any) []*v1.ImportOperation {
	t.Helper()
	return readStream(t, mode, "orders", "backfill", answer)
}

func ordersPage(nodes ...any) any {
	return map[string]any{"orders": map[string]any{"nodes": nodes, "pageInfo": map[string]any{}}}
}

func deliver(t *testing.T, mode, topic, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	const secret, url = "fixture-callback-secret", "https://app.example.com/hooks/commerce/fixture-key"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	registry := integrations.NewRegistry()
	if err := registry.Register(shopify.New(nil)); err != nil {
		t.Fatal(err)
	}
	var executor integrations.CallbackExecutor = registry
	if mode == "grpc" {
		executor = integrationstest.Remote(t, registry).(integrations.CallbackExecutor)
	}
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		ProviderId: shopify.ID, SettingsVersion: 1, Method: http.MethodPost, Body: []byte(body), Url: url,
		Oauth: &v1.OAuthCallback{Account: "fixture.myshopify.com", ClientSecret: secret, ExpectedUrl: url},
		Headers: []*v1.CallbackHeader{
			{Name: "x-shopify-hmac-sha256", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "x-shopify-shop-domain", Values: [][]byte{[]byte("fixture.myshopify.com")}},
			{Name: "x-shopify-topic", Values: [][]byte{[]byte(topic)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

var (
	returned = []refund{
		{"1000", []transaction{{"refund", "success", "4.00", "USD"}, {"refund", "failure", "9.00", "USD"}, {"refund", "success", "0.50", "USD"}}},
		{"999", []transaction{{"refund", "success", "10.00", "USD"}}},
		// Still on its way, so the sum is not known.
		{"1001", []transaction{{"refund", "success", "1.00", "USD"}, {"refund", "pending", "2.00", "USD"}}},
		// Returned no money.
		{"1002", nil},
	}
	states = map[string]struct {
		state   state
		refunds []string
	}{
		"paid":                 {paidState(nil), nil},
		"partly refunded":      {paidState(func(s *state) { s.status, s.refunds = "partially_refunded", returned }), []string{"gid://shopify/Refund/999 10", "gid://shopify/Refund/1000 4.5"}},
		"refunded":             {paidState(func(s *state) { s.status, s.refunds = "refunded", returned[1:2] }), []string{"gid://shopify/Refund/999 10"}},
		"cancelled unrefunded": {paidState(func(s *state) { s.cancelled = "2026-12-02T15:00:00Z" }), nil},
	}
)

// An order reads the same through a webhook and the import, with its refunds and its cancellation.
func TestAShopifyOrderAsItStandsNow(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		for _, name := range slices.Sorted(maps.Keys(states)) {
			test := states[name]
			t.Run(mode+" "+name, func(t *testing.T) {
				operations := readOrders(t, mode, func(string, map[string]any) any { return ordersPage(test.state.node()) })
				delivery := deliver(t, mode, "orders/updated", test.state.posted()).GetBusinessEvents()
				if len(operations) != 1 || len(delivery.GetOperations()) != 1 {
					t.Fatalf("imported %v, delivered %v", operations, delivery)
				}
				got := delivery.GetOperations()[0].GetOrder()
				if !proto.Equal(got, operations[0].GetEvent().GetOrder()) {
					t.Errorf("imported %v, delivered %v", operations, got)
				}
				if got.GetTotal() != "30" || got.GetUpdatedAt() != "2026-12-04T15:00:00Z" || got.GetCancelledAt() != test.state.cancelled {
					t.Errorf("order = %v", got)
				}
				var listed []string
				for _, refund := range got.GetRefunds() {
					listed = append(listed, refund.GetExternalId()+" "+refund.GetTotal())
					if refund.GetOccurredAt() != "2026-12-03T15:00:00Z" {
						t.Errorf("refund = %v", refund)
					}
				}
				if !slices.Equal(listed, test.refunds) {
					t.Errorf("refunds = %v", listed)
				}
			})
		}
	}
}

func TestShopifyDeliveriesThatStateNoOrder(t *testing.T) {
	foreign := paidState(func(s *state) {
		s.status, s.refunds = "refunded", []refund{{"999", []transaction{{"refund", "success", "27.00", "EUR"}}}}
	})
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			// Each snapshot is a delivery of its own, and a retry the same one.
			seen := map[string]bool{}
			for _, s := range []state{states["paid"].state, states["partly refunded"].state, states["refunded"].state, states["cancelled unrefunded"].state} {
				id := deliver(t, mode, "orders/updated", s.posted()).GetBusinessEvents().GetDeliveryId()
				if id == "" || seen[id] || id != deliver(t, mode, "orders/paid", s.posted()).GetBusinessEvents().GetDeliveryId() {
					t.Errorf("delivery id %q of %v", id, s)
				}
				seen[id] = true
			}
			for name, test := range map[string]struct {
				topic, body string
				want        v1.CallbackOutcome
			}{
				"unpaid":          {"orders/updated", paidState(func(s *state) { s.status = "pending" }).posted(), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"voided":          {"orders/updated", paidState(func(s *state) { s.status = "voided" }).posted(), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"no place for it": {"orders/updated", paidState(func(s *state) { s.currency = "POINTS" }).posted(), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				// The import reads the shop's currency, which the webhook lacks here.
				"refunded in another currency": {"orders/updated", foreign.posted(), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"another topic":                {"orders/create", paidState(nil).posted(), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"not an order":                 {"orders/updated", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			} {
				if got := deliver(t, mode, test.topic, test.body); got.GetOutcome() != test.want || got.GetBusinessEvents() != nil {
					t.Errorf("%s = %v", name, got)
				}
			}
		})
	}
}

func TestShopifyRecordsTheImportCannotReturnAreNamed(t *testing.T) {
	points := paidState(func(s *state) { s.currency = "POINTS" }).node()
	undated := paidState(nil).node()
	undated["processedAt"] = nil
	unpaid := paidState(func(s *state) { s.status, s.currency = "pending", "POINTS" }).node()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			operations := readOrders(t, mode, func(string, map[string]any) any { return ordersPage(points, unpaid, undated) })
			want := []v1.SkippedRecordReason{v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}
			if len(operations) != len(want) {
				t.Fatalf("operations = %v", operations)
			}
			for i, operation := range operations {
				if operation.GetSkipped().GetExternalId() != "gid://shopify/Order/42" || operation.GetSkipped().GetReason() != want[i] {
					t.Errorf("operation = %v", operation)
				}
			}
		})
	}
}

func TestShopifyReadsEveryTransactionOfARefund(t *testing.T) {
	node := paidState(func(s *state) { s.status, s.refunds = "refunded", returned[1:2] }).node()
	first := node["refunds"].([]any)[0].(map[string]any)["transactions"].(map[string]any)
	first["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "more"}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			operations := readOrders(t, mode, func(query string, variables map[string]any) any {
				if !strings.Contains(query, "RefundTransactions") {
					return ordersPage(node)
				}
				if variables["id"] != "gid://shopify/Refund/999" || variables["after"] != "more" {
					t.Errorf("variables = %v", variables)
				}
				return map[string]any{"node": map[string]any{"transactions": map[string]any{
					"nodes":    []any{map[string]any{"kind": "REFUND", "status": "SUCCESS", "amountSet": shopMoneyOf("2.50", "USD")}},
					"pageInfo": map[string]any{},
				}}}
			})
			if refunds := operations[0].GetEvent().GetOrder().GetRefunds(); len(refunds) != 1 || refunds[0].GetTotal() != "12.5" {
				t.Errorf("refunds = %v", refunds)
			}
		})
	}
}

func TestAShopifyCustomerWithoutAReadableIDIsNamed(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			operations := readStream(t, mode, "customers", "all", func(string, map[string]any) any {
				return map[string]any{"customers": map[string]any{"nodes": []any{
					map[string]any{"id": "gid://shopify/Customer/unknown"}, map[string]any{"id": "gid://shopify/Customer/7"},
				}, "pageInfo": map[string]any{}}}
			})
			if len(operations) != 2 || operations[0].GetSkipped().GetExternalId() != "gid://shopify/Customer/unknown" ||
				operations[0].GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID ||
				operations[1].GetCustomer().GetExternalId() != "7" {
				t.Errorf("operations = %v", operations)
			}
		})
	}
}
