package shopify_test

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const paidOrder = `{
	"id":42,"admin_graphql_api_id":"gid://shopify/Order/42","processed_at":"2026-12-16T10:00:00-05:00","updated_at":"2026-12-16T10:05:00-05:00",
	"currency":"USD","total_price":"7.50","email":"buyer@example.com","financial_status":"paid",
	"line_items":[{"product_id":23,"variant_id":7,"title":"Tea","sku":"TEA","quantity":2,"price":"3.75"}]
}`

func TestShopifyPaidOrderCallback(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		reference := orderReference(t, mode, delivery("orders/paid", paidOrder))
		// The body tells of the buyer too, and only the store is asked.
		assert.Nil(t, reference.GetPerson())
		assert.Empty(t, reference.GetFacts())
	})
}

func TestShopifyCallbackThatIsNotAuthentic(t *testing.T) {
	anotherStore := delivery("orders/paid", paidOrder)
	anotherStore.Headers[1].Values[0] = []byte("other.myshopify.com")
	changedBytes := delivery("orders/paid", paidOrder)
	changedBytes.Body = append(changedBytes.Body, '\n')
	for name, req := range map[string]*v1.VerifyCallbackRequest{"another store": anotherStore, "changed bytes": changedBytes} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				response := verify(t, mode, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	// Anyone can sign with an empty key.
	noClient := deliverySignedWith("orders/paid", paidOrder, "")
	noClient.Account.Access = nil
	for name, req := range map[string]*v1.VerifyCallbackRequest{
		"no client": noClient, "an empty secret": deliverySignedWith("orders/paid", paidOrder, ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				response := verify(t, mode, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

// subscribe asks for the orders subscription at callbackAddress, or for none.
func subscribe(t *testing.T, executor integrations.Executor, active bool) {
	t.Helper()
	result, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: shop, TopicId: "orders", Url: callbackAddress, Active: active,
	})
	require.NoError(t, err)
	require.Nil(t, result.GetIssue())
}

func subscriptionID(number int) string {
	return fmt.Sprintf("gid://shopify/WebhookSubscription/%d", number)
}

// A subscription that goes between the list and the write is made anew, or is removed already.
func TestShopifySubscriptionThatIsGone(t *testing.T) {
	for name, test := range map[string]struct {
		active bool
		writes []string
	}{
		"active":   {true, []string{"update " + subscriptionID(8), "create ORDERS_PAID", "create ORDERS_UPDATED"}},
		"inactive": {false, []string{"delete " + subscriptionID(8)}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				gone := object{"userErrors": list{object{"field": list{"id"}, "message": "Webhook subscription does not exist"}}}
				var writes []string
				write := func(kind string, of any) { writes = append(writes, fmt.Sprintf("%s %v", kind, of)) }
				subscribe(t, executorFor(t, mode, adminAPI(t, func(query string, variables object) any {
					switch {
					case strings.Contains(query, "webhookSubscriptionCreate"):
						write("create", variables["topic"])
						return data(object{"webhookSubscriptionCreate": object{"webhookSubscription": object{"id": subscriptionID(8 + len(writes))}}})
					case strings.Contains(query, "webhookSubscriptionUpdate"):
						write("update", variables["id"])
						return data(object{"webhookSubscriptionUpdate": gone})
					case strings.Contains(query, "webhookSubscriptionDelete"):
						write("delete", variables["id"])
						return data(object{"webhookSubscriptionDelete": gone})
					}
					assert.Contains(t, query, "webhookSubscriptions(")
					return data(object{"webhookSubscriptions": object{
						"nodes": list{object{"id": subscriptionID(8), "uri": callbackAddress, "topic": "ORDERS_PAID"}},
					}})
				})), test.active)
				assert.Equal(t, test.writes, writes)
			})
		})
	}
}

// An existing subscription of orders/paid alone, with the fields an earlier release asked for, gets
// them and the other topic; asking again writes nothing.
func TestShopifyOrderSubscriptionLifecycle(t *testing.T) {
	foreign := object{"id": subscriptionID(100), "uri": "https://other.example.com/hook", "topic": "ORDERS_PAID"}
	for name, test := range map[string]struct {
		existing         list
		written, removed []string
	}{
		"new": {
			written: []string{"create ORDERS_PAID", "create ORDERS_UPDATED"},
			removed: []string{"delete " + subscriptionID(9), "delete " + subscriptionID(10)},
		},
		"of one topic": {
			existing: list{object{
				"id": subscriptionID(8), "uri": callbackAddress, "topic": "ORDERS_PAID", "includeFields": list{"admin_graphql_api_id", "line_items"},
			}},
			written: []string{"update " + subscriptionID(8), "create ORDERS_UPDATED"},
			removed: []string{"delete " + subscriptionID(8), "delete " + subscriptionID(9)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				stored := []object{foreign}
				for _, one := range test.existing {
					stored = append(stored, maps.Clone(one.(object)))
				}
				var writes []string
				next := 8
				executor := executorFor(t, mode, adminAPI(t, func(query string, variables object) any {
					asked, _ := variables["subscription"].(object)
					written := func(id any) object { return object{"webhookSubscription": object{"id": id}} }
					switch {
					case strings.Contains(query, "webhookSubscriptionCreate"):
						next++
						stored = append(stored, object{
							"id": subscriptionID(next), "uri": asked["uri"], "topic": variables["topic"], "includeFields": asked["includeFields"],
						})
						writes = append(writes, fmt.Sprint("create ", variables["topic"]))
						return data(object{"webhookSubscriptionCreate": written(subscriptionID(next))})
					case strings.Contains(query, "webhookSubscriptionUpdate"):
						for _, one := range stored {
							if one["id"] == variables["id"] {
								one["includeFields"] = asked["includeFields"]
							}
						}
						writes = append(writes, fmt.Sprint("update ", variables["id"]))
						return data(object{"webhookSubscriptionUpdate": written(variables["id"])})
					case strings.Contains(query, "webhookSubscriptionDelete"):
						stored = slices.DeleteFunc(stored, func(one object) bool { return one["id"] == variables["id"] })
						writes = append(writes, fmt.Sprint("delete ", variables["id"]))
						return data(object{"webhookSubscriptionDelete": object{"deletedWebhookSubscriptionId": variables["id"]}})
					}
					assert.Contains(t, query, "webhookSubscriptions(")
					return data(object{"webhookSubscriptions": object{"nodes": stored}})
				}))
				subscribe(t, executor, true)
				subscribe(t, executor, true)
				require.Equal(t, test.written, writes)
				require.Len(t, stored, 3)
				for _, kept := range stored[1:] {
					assert.Equal(t, callbackAddress, kept["uri"], kept["topic"])
					assert.Subset(t, kept["includeFields"],
						list{"admin_graphql_api_id", "updated_at", "cancelled_at", "financial_status", "refunds"}, kept["topic"])
				}
				subscribe(t, executor, false)
				subscribe(t, executor, false)
				assert.Equal(t, []object{foreign}, stored)
				assert.ElementsMatch(t, test.removed, writes[2:])
			})
		})
	}
}

// The request a caller's tests build is one the adapter takes for a paid order.
func TestShopifyPaidOrderFixture(t *testing.T) {
	fixture := integrationstest.ShopifyPaidOrder(t.Context(), callbackAddress, callbackSecret, "fixture.myshopify.com", "42", "2026-12-16T10:00:00Z")
	body, err := io.ReadAll(fixture.Body)
	require.NoError(t, err)
	req := &v1.VerifyCallbackRequest{
		Account:     delivery("", "").GetAccount(),
		ExpectedUrl: callbackAddress, Url: callbackAddress, Method: fixture.Method, Body: body,
	}
	for name, values := range fixture.Header {
		require.Len(t, values, 1, name)
		req.Headers = append(req.Headers, &v1.CallbackHeader{Name: name, Values: [][]byte{[]byte(values[0])}})
	}
	each(t, func(t *testing.T, mode string) { orderReference(t, mode, req) })
}
