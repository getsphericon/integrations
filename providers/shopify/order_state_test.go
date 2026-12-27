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

func orNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func money(value string) map[string]any {
	return map[string]any{"shopMoney": map[string]any{"amount": value, "currencyCode": "USD"}}
}

func page(nodes ...any) map[string]any {
	return map[string]any{"nodes": append([]any{}, nodes...), "pageInfo": map[string]any{}}
}

func transaction(kind, status, amount string) any {
	return map[string]any{"kind": kind, "status": status, "amountSet": money(amount)}
}

func refundOf(id string, units int, transactions ...any) any {
	lines := page()
	if units != 0 {
		lines = page(map[string]any{"quantity": units, "lineItem": map[string]any{"id": "gid://shopify/LineItem/1"}})
	}
	return map[string]any{"id": "gid://shopify/Refund/" + id, "createdAt": "2026-12-03T15:00:00Z",
		"transactions": page(transactions...), "refundLineItems": lines}
}

func lineOf(id string, current int, price string) any {
	return map[string]any{"id": "gid://shopify/LineItem/" + id, "product": map[string]any{"id": "gid://shopify/Product/" + id},
		"variant": nil, "title": "Notebook", "sku": nil, "currentQuantity": current, "originalUnitPriceSet": money(price)}
}

type state struct {
	status, received, cancelled string
	lines, refunds              []any
}

func stateOf(change func(*state)) state {
	s := state{status: "PAID", received: "30.0", lines: []any{lineOf("1", 2, "15.0")}}
	if change != nil {
		change(&s)
	}
	return s
}

// node is the order as the Admin API answers it.
func (s state) node() map[string]any {
	return map[string]any{
		"id": "gid://shopify/Order/42", "processedAt": "2026-12-01T15:00:00Z", "updatedAt": "2026-12-04T15:00:00Z",
		"cancelledAt": orNil(s.cancelled), "email": "ada@example.com", "displayFinancialStatus": s.status,
		"totalReceivedSet": money(s.received), "refunds": append([]any{}, s.refunds...), "lineItems": page(s.lines...),
	}
}

func executorFor(t *testing.T, mode string, client *http.Client) any {
	t.Helper()
	registry := integrations.NewRegistry()
	if err := registry.Register(shopify.New(client)); err != nil {
		t.Fatal(err)
	}
	if mode == "grpc" {
		return integrationstest.Remote(t, registry)
	}
	return registry
}

func adminAPI(t *testing.T, answer func(query string, variables map[string]any) any) *http.Client {
	t.Helper()
	return &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(answer(request.Query, request.Variables))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
}

func data(value map[string]any) any { return map[string]any{"data": value} }

var connection = &v1.OAuthConnection{Account: "fixture.myshopify.com", AccessToken: "fixture-access"}

// readStream returns what the import makes of a page of a stream.
func readStream(t *testing.T, mode, stream, syncMode string, answer func(query string, variables map[string]any) any) []*v1.ImportOperation {
	t.Helper()
	executor := executorFor(t, mode, adminAPI(t, answer)).(integrations.ImportStreamReader)
	result, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: shopify.ID, SettingsVersion: 1, AccountId: "fixture.myshopify.com", StreamId: stream, SyncMode: syncMode,
		Oauth: connection, Window: &v1.ImportReadWindow{OccurredBefore: "2027-01-01T00:00:00Z"},
	})
	if err != nil || result.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
		t.Fatalf("page = %v, %v", result, err)
	}
	return result.GetOperations()
}

func readOrders(t *testing.T, mode string, nodes ...any) []*v1.ImportOperation {
	t.Helper()
	return readStream(t, mode, "orders", "backfill", func(string, map[string]any) any {
		return data(map[string]any{"orders": page(nodes...)})
	})
}

func resolve(t *testing.T, mode string, answer func(query string, variables map[string]any) any) *v1.ResolveNotificationResponse {
	t.Helper()
	executor := executorFor(t, mode, adminAPI(t, answer)).(integrations.NotificationResolver)
	result, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		ProviderId: shopify.ID, SettingsVersion: 1, AccountId: "fixture.myshopify.com", Oauth: connection,
		Reference: &v1.NotificationReference{Kind: "order", Id: "gid://shopify/Order/42", DeliveryId: "order:1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func resolveNode(t *testing.T, mode string, node any) []*v1.EventSourceResult {
	t.Helper()
	return resolve(t, mode, func(_ string, variables map[string]any) any {
		if variables["id"] != "gid://shopify/Order/42" {
			t.Errorf("variables = %v", variables)
		}
		return data(map[string]any{"order": node})
	}).GetOperations().GetItems()
}

var (
	// Two of the three units stand, and one was returned.
	returned = []any{
		refundOf("1000", 1, transaction("REFUND", "SUCCESS", "4.0"), transaction("REFUND", "FAILURE", "9.0"), transaction("REFUND", "SUCCESS", "0.5")),
		refundOf("999", 0, transaction("SALE", "SUCCESS", "30.0"), transaction("REFUND", "SUCCESS", "10.0")),
		// Still on its way, so the sum is not known.
		refundOf("1001", 0, transaction("REFUND", "SUCCESS", "1.0"), transaction("REFUND", "PENDING", "2.0")),
		// Returned no money.
		refundOf("1002", 0),
	}
	both = []string{"gid://shopify/Refund/999 10", "gid://shopify/Refund/1000 4.5"}
)

// An order reads the same when a webhook named it and in the import.
func TestAShopifyOrderAsItStandsNow(t *testing.T) {
	states := map[string]struct {
		state           state
		total, quantity string
		refunds         []string
	}{
		"paid":            {stateOf(nil), "30", "2", nil},
		"partly refunded": {stateOf(func(s *state) { s.status, s.refunds = "PARTIALLY_REFUNDED", returned }), "30", "3", both},
		// An edit removed the units of the second line, and added nothing to the money received.
		"edited": {stateOf(func(s *state) { s.lines = append(s.lines, lineOf("2", 0, "500.0")) }), "30", "2", nil},
		// A deposit of 50 on an order of 100, returned in full.
		"deposit returned": {stateOf(func(s *state) {
			s.status, s.received, s.refunds = "PARTIALLY_PAID", "50.0", []any{refundOf("999", 0, transaction("REFUND", "SUCCESS", "50.0"))}
		}), "50", "2", []string{"gid://shopify/Refund/999 50"}},
		"deposit cancelled": {stateOf(func(s *state) { s.status, s.cancelled = "PARTIALLY_PAID", "2026-12-02T15:00:00Z" }), "30", "2", nil},
		"cancelled":         {stateOf(func(s *state) { s.cancelled = "2026-12-02T15:00:00Z" }), "30", "2", nil},
		// A line the contract cannot hold is left out, and the order stays.
		"with a broken line": {stateOf(func(s *state) { s.lines = append(s.lines, lineOf("2", 1, "-5.0")) }), "30", "2", nil},
	}
	for _, mode := range []string{"embedded", "grpc"} {
		for _, name := range slices.Sorted(maps.Keys(states)) {
			test := states[name]
			t.Run(mode+" "+name, func(t *testing.T) {
				imported := readOrders(t, mode, test.state.node())
				resolved := resolveNode(t, mode, test.state.node())
				if len(imported) != 1 || len(resolved) != 1 {
					t.Fatalf("imported %v, resolved %v", imported, resolved)
				}
				got := resolved[0].GetOrder()
				if !proto.Equal(got, imported[0].GetEvent().GetOrder()) {
					t.Errorf("imported %v, resolved %v", imported, got)
				}
				if got.GetTotal() != test.total || got.GetUpdatedAt() != "2026-12-04T15:00:00Z" || got.GetCancelledAt() != test.state.cancelled ||
					len(got.GetLines()) != 1 || got.GetLines()[0].GetQuantity() != test.quantity || got.GetLines()[0].GetUnitPrice() != "15" {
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

func TestShopifyOrdersThatAreNotReported(t *testing.T) {
	unpaid := stateOf(func(s *state) { s.status = "PENDING" }).node()
	deposit := stateOf(func(s *state) { s.status = "PARTIALLY_PAID" }).node()
	points := stateOf(nil).node()
	points["totalReceivedSet"] = map[string]any{"shopMoney": map[string]any{"amount": "30.0", "currencyCode": "POINTS"}}
	undated := stateOf(nil).node()
	undated["processedAt"] = nil
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			operations := readOrders(t, mode, points, unpaid, deposit, undated)
			want := []v1.SkippedRecordReason{v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}
			if len(operations) != len(want) {
				t.Fatalf("operations = %v", operations)
			}
			for i, operation := range operations {
				if operation.GetSkipped().GetExternalId() != "gid://shopify/Order/42" || operation.GetSkipped().GetReason() != want[i] {
					t.Errorf("operation = %v", operation)
				}
			}
			for _, node := range []any{points, unpaid, deposit, undated} {
				if got := resolveNode(t, mode, node); len(got) != 1 || got[0].GetIgnore() == nil {
					t.Errorf("resolved %v", got)
				}
			}
			gone := resolve(t, mode, func(string, map[string]any) any { return data(map[string]any{"order": nil}) })
			if gone.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
				t.Errorf("gone = %v", gone)
			}
			throttled := resolve(t, mode, func(string, map[string]any) any {
				return map[string]any{"errors": []any{map[string]any{"extensions": map[string]any{"code": "THROTTLED"}}}}
			})
			if throttled.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || throttled.GetResult() != nil {
				t.Errorf("throttled = %v", throttled)
			}
			unread := resolve(t, mode, func(string, map[string]any) any { return map[string]any{"errors": "fixture"} })
			if unread.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || unread.GetResult() != nil {
				t.Errorf("errors of another shape = %v", unread)
			}
		})
	}
}

func deliver(t *testing.T, mode, topic, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	const secret, url = "fixture-callback-secret", "https://app.example.com/hooks/commerce/fixture-key"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	response, err := executorFor(t, mode, nil).(integrations.CallbackExecutor).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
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

func TestShopifyDeliveriesNameTheOrder(t *testing.T) {
	const order = `{"admin_graphql_api_id":"gid://shopify/Order/42","financial_status":"paid","updated_at":"2026-12-04T10:00:00-05:00"}`
	refunded := strings.Replace(order, `"paid"`, `"refunded"`, 1)
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			// Each snapshot is a delivery of its own, and a retry the same one.
			id := func(topic, body string) string {
				references := deliver(t, mode, topic, body).GetBusinessEvents().GetNotificationReferences()
				if len(references) != 1 {
					t.Fatalf("references = %v", references)
				}
				return references[0].GetDeliveryId()
			}
			if id("orders/updated", order) != id("orders/paid", order) || id("orders/updated", order) == id("orders/updated", refunded) {
				t.Error("delivery ids do not follow the snapshot")
			}
			// An order edit can leave a deposit, so the read decides.
			id("orders/updated", strings.Replace(order, `"paid"`, `"partially_paid"`, 1))
			for name, test := range map[string]struct {
				topic, body string
				want        v1.CallbackOutcome
			}{
				"unpaid":        {"orders/updated", strings.Replace(order, `"paid"`, `"pending"`, 1), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"voided":        {"orders/updated", strings.Replace(order, `"paid"`, `"voided"`, 1), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"another topic": {"orders/create", order, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
				"not an order":  {"orders/updated", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			} {
				if got := deliver(t, mode, test.topic, test.body); got.GetOutcome() != test.want || got.GetBusinessEvents() != nil {
					t.Errorf("%s = %v", name, got)
				}
			}
		})
	}
}

func TestShopifyReadsEveryPageOfARefund(t *testing.T) {
	more := map[string]any{"hasNextPage": true, "endCursor": "more"}
	refund := refundOf("999", 1, transaction("REFUND", "SUCCESS", "10.0")).(map[string]any)
	refund["transactions"].(map[string]any)["pageInfo"] = more
	refund["refundLineItems"].(map[string]any)["pageInfo"] = more
	node := stateOf(func(s *state) { s.status, s.refunds = "REFUNDED", []any{refund} }).node()
	answer := func(query string, variables map[string]any) any {
		switch {
		case strings.HasPrefix(query, "query Orders"):
			return data(map[string]any{"orders": page(node)})
		case strings.HasPrefix(query, "query Order("):
			return data(map[string]any{"order": node})
		case variables["id"] != "gid://shopify/Refund/999" || variables["after"] != "more":
			t.Errorf("variables = %v", variables)
		}
		if strings.HasPrefix(query, "query RefundTransactions") {
			return data(map[string]any{"node": map[string]any{"transactions": page(transaction("REFUND", "SUCCESS", "2.5"))}})
		}
		return data(map[string]any{"node": map[string]any{"refundLineItems": page(
			map[string]any{"quantity": 1, "lineItem": map[string]any{"id": "gid://shopify/LineItem/1"}})}})
	}
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			imported := readStream(t, mode, "orders", "backfill", answer)[0].GetEvent().GetOrder()
			resolved := resolve(t, mode, answer).GetOperations().GetItems()[0].GetOrder()
			for _, order := range []*v1.Order{imported, resolved} {
				if len(order.GetRefunds()) != 1 || order.GetRefunds()[0].GetTotal() != "12.5" || order.GetLines()[0].GetQuantity() != "4" {
					t.Errorf("order = %v", order)
				}
			}
		})
	}
}

func TestAShopifyCustomerWithoutAReadableIDIsNamed(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			operations := readStream(t, mode, "customers", "all", func(string, map[string]any) any {
				return data(map[string]any{"customers": page(
					map[string]any{"id": "gid://shopify/Customer/unknown"}, map[string]any{"id": "gid://shopify/Customer/7"},
				)})
			})
			if len(operations) != 2 || operations[0].GetSkipped().GetExternalId() != "gid://shopify/Customer/unknown" ||
				operations[0].GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID ||
				operations[1].GetCustomer().GetExternalId() != "7" {
				t.Errorf("operations = %v", operations)
			}
		})
	}
}
