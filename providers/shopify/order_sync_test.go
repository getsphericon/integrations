package shopify_test

import (
	"encoding/json"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestShopifyOrderPage(t *testing.T) {
	const order = `{
		"id":"gid://shopify/Order/42","displayFinancialStatus":"PAID","email":"ada@example.com",
		"processedAt":"2026-12-01T10:00:00-05:00","updatedAt":"2026-12-01T12:30:00-05:00",
		"totalReceivedSet":{"shopMoney":{"amount":"28.50","currencyCode":"USD"}},
		"lineItems":{"nodes":[{
			"product":{"id":"gid://shopify/Product/7"},"variant":{"id":"gid://shopify/ProductVariant/8"},
			"title":"Notebook","sku":"N1","currentQuantity":2,
			"originalUnitPriceSet":{"shopMoney":{"amount":"12.50","currencyCode":"USD"}}
		}],"pageInfo":{"hasNextPage":false}}
	}`
	each(t, func(t *testing.T, mode string) {
		result := importPage(t, mode, &v1.ReadImportPageRequest{
			Account: shop, StreamId: "orders", SyncMode: "backfill", Checkpoint: []byte("previous-page"),
			Window: &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"},
		}, func(_ string, variables object) any {
			assert.Equal(t, "previous-page", variables["after"])
			assert.Equal(t, "(financial_status:paid OR financial_status:partially_paid OR financial_status:partially_refunded OR financial_status:refunded)"+
				" updated_at:>='2026-12-01T00:00:00Z' updated_at:<'2026-12-02T00:00:00Z'", variables["filter"])
			return data(object{"orders": pageBefore("next-page", json.RawMessage(order))})
		})
		assert.Nil(t, result.GetIssue())
		assert.False(t, result.GetComplete())
		assert.Equal(t, "next-page", string(result.GetCheckpoint()))
		require.Len(t, result.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(&v1.Order{
			ExternalId: "gid://shopify/Order/42", OccurredAt: "2026-12-01T15:00:00Z", UpdatedAt: "2026-12-01T17:30:00Z",
			Email: "ada@example.com", Currency: "USD", Total: "28.5",
			Lines: []*v1.OrderLine{{
				ProductId: "gid://shopify/Product/7", VariantId: "gid://shopify/ProductVariant/8",
				Name: "Notebook", Sku: "N1", Quantity: "2", UnitPrice: "12.5",
			}},
		}, result.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
	})
}
