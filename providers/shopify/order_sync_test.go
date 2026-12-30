package shopify_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/shopify"
)

func TestShopifyOrderPage(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				var request struct {
					Query     string
					Variables map[string]any
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if req.URL.Host != "sample-store.myshopify.com" || req.Header.Get("X-Shopify-Access-Token") != "fixture-access" ||
					request.Variables["after"] != "previous-page" ||
					request.Variables["filter"] != "(financial_status:paid OR financial_status:partially_paid OR financial_status:partially_refunded OR financial_status:refunded) updated_at:>='2026-12-01T00:00:00Z' updated_at:<'2026-12-02T00:00:00Z'" {
					t.Fatal("unexpected order request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"data":{"orders":{"nodes":[{"id":"gid://shopify/Order/42","displayFinancialStatus":"PAID","processedAt":"2026-12-01T10:00:00-05:00","updatedAt":"2026-12-01T12:30:00-05:00","email":"ada@example.com","totalReceivedSet":{"shopMoney":{"amount":"28.50","currencyCode":"USD"}},"lineItems":{"nodes":[{"product":{"id":"gid://shopify/Product/7"},"variant":{"id":"gid://shopify/ProductVariant/8"},"title":"Notebook","sku":"N1","currentQuantity":2,"originalUnitPriceSet":{"shopMoney":{"amount":"12.50","currencyCode":"USD"}}}],"pageInfo":{"hasNextPage":false}}}],"pageInfo":{"hasNextPage":true,"endCursor":"next-page"}}}}`))}, nil
			})}
			registry := executor.NewRegistry()
			if err := registry.Register(shopify.New(client)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.ImportStreamReader = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
				Account: &v1.Account{
					ProviderId: shopify.ID, SettingsVersion: shopify.SettingsVersion, Id: "sample-store.myshopify.com",
					Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "fixture-access"}},
				},
				StreamId: "orders", SyncMode: "backfill", Checkpoint: []byte("previous-page"),
				Window: &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"},
			})
			if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || page.GetComplete() || string(page.GetCheckpoint()) != "next-page" || len(page.GetOperations()) != 1 {
				t.Fatalf("expected an order and continuation, issue=%v error=%v", page.GetIssue().GetKind(), err)
			}
			order := page.GetOperations()[0].GetEvent().GetOrder()
			if order.GetExternalId() != "gid://shopify/Order/42" || order.GetOccurredAt() != "2026-12-01T15:00:00Z" ||
				order.GetEmail() != "ada@example.com" || order.GetCurrency() != "USD" || order.GetTotal() != "28.5" {
				t.Fatal("order was not normalized")
			}
			if len(order.GetLines()) != 1 || order.GetLines()[0].GetProductId() != "gid://shopify/Product/7" ||
				order.GetLines()[0].GetVariantId() != "gid://shopify/ProductVariant/8" || order.GetLines()[0].GetName() != "Notebook" ||
				order.GetLines()[0].GetSku() != "N1" || order.GetLines()[0].GetQuantity() != "2" || order.GetUpdatedAt() != "2026-12-01T17:30:00Z" || order.GetLines()[0].GetUnitPrice() != "12.5" {
				t.Fatal("order line was not normalized")
			}
		})
	}
}
