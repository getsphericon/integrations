package shopify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func orNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func money(value, currency string) object {
	return object{"shopMoney": object{"amount": value, "currencyCode": currency}}
}

func page(nodes ...any) object {
	return object{"nodes": append(list{}, nodes...), "pageInfo": object{}}
}

// pageBefore is a page that another one follows at cursor.
func pageBefore(cursor string, nodes ...any) object {
	return object{"nodes": append(list{}, nodes...), "pageInfo": object{"hasNextPage": true, "endCursor": cursor}}
}

func transaction(kind, status, amount string) object {
	return object{"kind": kind, "status": status, "amountSet": money(amount, "USD")}
}

func returnedUnits(units int) object {
	return object{"quantity": units, "lineItem": object{"id": "gid://shopify/LineItem/1"}}
}

func refundOf(id string, units int, transactions ...any) object {
	lines := page()
	if units != 0 {
		lines = page(returnedUnits(units))
	}
	return object{
		"id": "gid://shopify/Refund/" + id, "createdAt": "2026-12-03T15:00:00Z",
		"transactions": page(transactions...), "refundLineItems": lines,
	}
}

func lineOf(id string, current int, price string) object {
	return object{
		"id": "gid://shopify/LineItem/" + id, "product": object{"id": "gid://shopify/Product/" + id},
		"variant": nil, "title": "Notebook", "sku": nil, "currentQuantity": current, "originalUnitPriceSet": money(price, "USD"),
	}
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
func (s state) node() object {
	return object{
		"id": "gid://shopify/Order/42", "processedAt": "2026-12-01T15:00:00Z", "updatedAt": "2026-12-04T15:00:00Z",
		"cancelledAt": orNil(s.cancelled), "email": "ada@example.com", "displayFinancialStatus": s.status,
		"totalReceivedSet": money(s.received, "USD"), "refunds": append(list{}, s.refunds...), "lineItems": page(s.lines...),
	}
}

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, run func(t *testing.T, mode string)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) { run(t, mode) })
	}
}

func executorFor(t *testing.T, mode string, client *http.Client) integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(shopify.New(client)))
	if mode == "grpc" {
		return integrationstest.Remote(t, registry)
	}
	return registry
}

// adminAPI is the GraphQL endpoint of shop. Every request has to come to it with the store's access token.
func adminAPI(t *testing.T, answer func(query string, variables object) any) *http.Client {
	t.Helper()
	return &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, "https://fixture.myshopify.com/admin/api/2026-10/graphql.json", req.URL.String())
		assert.Equal(t, "fixture-access", req.Header.Get("X-Shopify-Access-Token"))
		var request struct {
			Query     string
			Variables object
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			assert.Fail(t, "not a GraphQL request", err.Error())
			return nil, err
		}
		body := jsontest.Of(answer(request.Query, request.Variables))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func data(value object) object { return object{"data": value} }

// failure is the answer to a request that Shopify refuses with a code.
func failure(code string) object {
	return object{"errors": list{object{"extensions": object{"code": code}}}}
}

var shop = &v1.Account{
	ProviderId: shopify.ID, SettingsVersion: shopify.SettingsVersion, Id: "fixture.myshopify.com",
	Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "fixture-access"}},
}

func importPage(t *testing.T, mode string, req *v1.ReadImportPageRequest, answer func(query string, variables object) any) *v1.ReadImportPageResponse {
	t.Helper()
	result, err := executorFor(t, mode, adminAPI(t, answer)).ReadImportPage(t.Context(), req)
	require.NoError(t, err)
	return result
}

// readStream returns what the import makes of a page of a stream.
func readStream(t *testing.T, mode, stream, syncMode string, answer func(query string, variables object) any) []*v1.ImportOperation {
	t.Helper()
	result := importPage(t, mode, &v1.ReadImportPageRequest{
		Account: shop, StreamId: stream, SyncMode: syncMode,
		Window: &v1.ImportReadWindow{OccurredBefore: "2027-01-01T00:00:00Z"},
	}, answer)
	require.Nil(t, result.GetIssue())
	return result.GetOperations()
}

func readOrders(t *testing.T, mode string, nodes ...any) []*v1.ImportOperation {
	t.Helper()
	return readStream(t, mode, "orders", "backfill", func(string, object) any {
		return data(object{"orders": page(nodes...)})
	})
}

func resolve(t *testing.T, mode string, answer func(query string, variables object) any) *v1.ResolveNotificationResponse {
	t.Helper()
	result, err := executorFor(t, mode, adminAPI(t, answer)).ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   shop,
		Reference: &v1.NotificationReference{Kind: "order", Id: "gid://shopify/Order/42", DeliveryId: "order:1"},
	})
	require.NoError(t, err)
	return result
}

// resolveNode returns the one thing a webhook of the order comes to.
func resolveNode(t *testing.T, mode string, node object) *v1.EventSourceResult {
	t.Helper()
	result := resolve(t, mode, func(_ string, variables object) any {
		assert.Equal(t, "gid://shopify/Order/42", variables["id"])
		return data(object{"order": node})
	})
	require.Nil(t, result.GetIssue())
	require.Len(t, result.GetOperations().GetItems(), 1)
	return result.GetOperations().GetItems()[0]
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
	for name, test := range map[string]struct {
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
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				imported := readOrders(t, mode, test.state.node())
				require.Len(t, imported, 1)
				order := resolveNode(t, mode, test.state.node()).GetOrder()
				require.NotNil(t, order)
				assert.Empty(t, cmp.Diff(order, imported[0].GetEvent().GetOrder(), protocmp.Transform()))
				assert.Equal(t, test.total, order.GetTotal())
				assert.Equal(t, "2026-12-04T15:00:00Z", order.GetUpdatedAt())
				assert.Equal(t, test.state.cancelled, order.GetCancelledAt())
				var refunds []string
				for _, refund := range order.GetRefunds() {
					refunds = append(refunds, refund.GetExternalId()+" "+refund.GetTotal())
					assert.Equal(t, "2026-12-03T15:00:00Z", refund.GetOccurredAt(), refund.GetExternalId())
				}
				assert.Equal(t, test.refunds, refunds)
				require.Len(t, order.GetLines(), 1)
				assert.Equal(t, "gid://shopify/Product/1", order.GetLines()[0].GetProductId())
				assert.Equal(t, test.quantity, order.GetLines()[0].GetQuantity())
				assert.Equal(t, "15", order.GetLines()[0].GetUnitPrice())
			})
		})
	}
}

func TestShopifyOrdersThatAreNotReported(t *testing.T) {
	points := stateOf(nil).node()
	points["totalReceivedSet"] = money("30.0", "POINTS")
	undated := stateOf(nil).node()
	undated["processedAt"] = nil
	for name, test := range map[string]struct {
		node object
		// skipped is why the import skips the order. It says nothing of one that was not paid.
		skipped v1.SkippedRecordReason
		ignored string
	}{
		"unpaid":  {node: stateOf(func(s *state) { s.status = "PENDING" }).node(), ignored: "the order was not paid"},
		"deposit": {node: stateOf(func(s *state) { s.status = "PARTIALLY_PAID" }).node(), ignored: "the order was not paid"},
		"points":  {points, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, "the order cannot be recorded"},
		"undated": {undated, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, "the order cannot be recorded"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				var want []*v1.ImportOperation
				if test.skipped != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
					want = append(want, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
						Skipped: &v1.SkippedRecord{ExternalId: "gid://shopify/Order/42", Reason: test.skipped},
					}})
				}
				assert.Empty(t, cmp.Diff(want, readOrders(t, mode, test.node), protocmp.Transform()))
				assert.Equal(t, test.ignored, resolveNode(t, mode, test.node).GetIgnore().GetReason())
			})
		})
	}
}

// An order that cannot be read or recorded takes no other order of its page with it.
func TestShopifyOrdersBesideThoseThatAreNotReported(t *testing.T) {
	undated := stateOf(nil).node()
	undated["processedAt"] = nil
	unpaid := stateOf(func(s *state) { s.status = "PENDING" }).node()
	each(t, func(t *testing.T, mode string) {
		operations := readOrders(t, mode, undated, unpaid, stateOf(nil).node())
		require.Len(t, operations, 2)
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, operations[0].GetSkipped().GetReason())
		assert.Equal(t, "gid://shopify/Order/42", operations[1].GetEvent().GetOrder().GetExternalId())
	})
}

func TestShopifyOrderThatCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		answer  object
		issue   v1.IssueKind
		ignored v1.NotificationIgnoreReason
	}{
		"gone":      {answer: data(object{"order": nil}), ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"throttled": {answer: failure("THROTTLED"), issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		// Without the errors it would read as an order that is gone.
		"errors of another shape": {
			answer: object{"data": object{"order": nil}, "errors": "fixture"}, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				result := resolve(t, mode, func(string, object) any { return test.answer })
				assert.Equal(t, test.issue, result.GetIssue().GetKind())
				assert.Equal(t, test.ignored, result.GetIgnored())
				assert.Nil(t, result.GetOperations())
				if test.issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					assert.Nil(t, result.GetResult())
				}
			})
		})
	}
}

const (
	callbackSecret  = "fixture-callback-secret"
	callbackAddress = "https://app.example.com/hooks/commerce/fixture-key"
)

// delivery is a webhook of shop as Shopify signs it.
func delivery(topic, body string) *v1.VerifyCallbackRequest {
	return deliverySignedWith(topic, body, callbackSecret)
}

// deliverySignedWith is a delivery of the app whose client secret signed it.
func deliverySignedWith(topic, body, secret string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{
			ProviderId: shopify.ID, SettingsVersion: 1, Id: "fixture.myshopify.com",
			Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientSecret: secret}},
		},
		ExpectedUrl: callbackAddress, Url: callbackAddress, Method: http.MethodPost, Body: []byte(body),
		Headers: []*v1.CallbackHeader{
			{Name: "x-shopify-hmac-sha256", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "x-shopify-shop-domain", Values: [][]byte{[]byte("fixture.myshopify.com")}},
			{Name: "x-shopify-topic", Values: [][]byte{[]byte(topic)}},
		},
	}
}

func verify(t *testing.T, mode string, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executorFor(t, mode, nil).VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return response
}

// orderReference returns the reference a delivery is taken for.
func orderReference(t *testing.T, mode string, req *v1.VerifyCallbackRequest) *v1.NotificationReference {
	t.Helper()
	response := verify(t, mode, req)
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
	assert.Empty(t, response.GetBusinessEvents().GetOperations())
	require.Len(t, response.GetBusinessEvents().GetNotificationReferences(), 1)
	reference := response.GetBusinessEvents().GetNotificationReferences()[0]
	assert.Equal(t, "order", reference.GetKind())
	assert.Equal(t, "gid://shopify/Order/42", reference.GetId())
	assert.NotEmpty(t, reference.GetDeliveryId())
	return reference
}

const snapshot = `{"admin_graphql_api_id":"gid://shopify/Order/42","financial_status":"paid","updated_at":"2026-12-04T10:00:00-05:00"}`

// snapshotOf is the order of snapshot in another financial status.
func snapshotOf(t *testing.T, status string) string {
	t.Helper()
	return jsontest.Edit(t, snapshot, jsontest.Replace("/financial_status", status))
}

func TestShopifyDeliveriesNameTheOrder(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		// Each snapshot is a delivery of its own, and a retry the same one.
		updated := orderReference(t, mode, delivery("orders/updated", snapshot)).GetDeliveryId()
		assert.Equal(t, updated, orderReference(t, mode, delivery("orders/updated", snapshot)).GetDeliveryId())
		assert.Equal(t, updated, orderReference(t, mode, delivery("orders/paid", snapshot)).GetDeliveryId())
		assert.NotEqual(t, updated, orderReference(t, mode, delivery("orders/updated", snapshotOf(t, "refunded"))).GetDeliveryId())
		// An order edit can leave a deposit, so the read decides.
		orderReference(t, mode, delivery("orders/updated", snapshotOf(t, "partially_paid")))
	})
}

func TestShopifyDeliveriesThatNameNoPaidOrder(t *testing.T) {
	for name, test := range map[string]struct {
		topic, body string
		want        v1.CallbackOutcome
	}{
		"unpaid":        {"orders/updated", snapshotOf(t, "pending"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"voided":        {"orders/updated", snapshotOf(t, "voided"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"another topic": {"orders/create", snapshot, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"not an order":  {"orders/updated", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				response := verify(t, mode, delivery(test.topic, test.body))
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

func TestShopifyReadsEveryPageOfARefund(t *testing.T) {
	node := stateOf(func(s *state) {
		s.status, s.refunds = "REFUNDED", []any{object{
			"id": "gid://shopify/Refund/999", "createdAt": "2026-12-03T15:00:00Z",
			"transactions":    pageBefore("more", transaction("REFUND", "SUCCESS", "10.0")),
			"refundLineItems": pageBefore("more", returnedUnits(1)),
		}}
	}).node()
	answer := func(t *testing.T) func(query string, variables object) any {
		return func(query string, variables object) any {
			switch {
			case strings.HasPrefix(query, "query Orders("):
				return data(object{"orders": page(node)})
			case strings.HasPrefix(query, "query Order("):
				return data(object{"order": node})
			}
			assert.Equal(t, object{"id": "gid://shopify/Refund/999", "after": "more"}, variables)
			if strings.HasPrefix(query, "query RefundTransactions(") {
				return data(object{"node": object{"transactions": page(transaction("REFUND", "SUCCESS", "2.5"))}})
			}
			assert.Contains(t, query, "query RefundLines(")
			return data(object{"node": object{"refundLineItems": page(returnedUnits(1))}})
		}
	}
	for name, read := range map[string]func(t *testing.T, mode string) *v1.Order{
		"imported": func(t *testing.T, mode string) *v1.Order {
			operations := readStream(t, mode, "orders", "backfill", answer(t))
			require.Len(t, operations, 1)
			return operations[0].GetEvent().GetOrder()
		},
		"resolved": func(t *testing.T, mode string) *v1.Order {
			items := resolve(t, mode, answer(t)).GetOperations().GetItems()
			require.Len(t, items, 1)
			return items[0].GetOrder()
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				order := read(t, mode)
				require.Len(t, order.GetRefunds(), 1)
				assert.Equal(t, "12.5", order.GetRefunds()[0].GetTotal())
				require.Len(t, order.GetLines(), 1)
				assert.Equal(t, "4", order.GetLines()[0].GetQuantity())
			})
		})
	}
}

func TestAShopifyCustomerWithoutAReadableIDIsNamed(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		operations := readStream(t, mode, "customers", "all", func(string, object) any {
			return data(object{"customers": page(
				object{"id": "gid://shopify/Customer/unknown"}, object{"id": "gid://shopify/Customer/7"},
			)})
		})
		require.Len(t, operations, 2)
		assert.Equal(t, "gid://shopify/Customer/unknown", operations[0].GetSkipped().GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, operations[0].GetSkipped().GetReason())
		assert.Equal(t, "7", operations[1].GetCustomer().GetExternalId())
	})
}
