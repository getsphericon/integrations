package integrationstest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

// ShopifyPaidOrder supplies the request sent by Shopify for a paid order fixture. It names the order,
// which the adapter then reads from the Admin API; another updatedAt is another delivery.
func ShopifyPaidOrder(ctx context.Context, target, secret, shop, orderID, updatedAt string) *http.Request {
	body := fmt.Sprintf(`{"admin_graphql_api_id":%q,"updated_at":%q,"financial_status":"paid"}`,
		"gid://shopify/Order/"+orderID, updatedAt)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("X-Shopify-Topic", "orders/paid")
	req.Header.Set("X-Shopify-Shop-Domain", shop)
	req.Header.Set("X-Shopify-Hmac-Sha256", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}
