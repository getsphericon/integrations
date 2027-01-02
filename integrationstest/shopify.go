package integrationstest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
)

// ShopifyPaidOrder supplies the request sent by Shopify for a paid order fixture. It names the order,
// which the adapter then reads from the Admin API; another updatedAt is another delivery.
func ShopifyPaidOrder(ctx context.Context, target, secret, shop, orderID, updatedAt string) *http.Request {
	// Strings can always be encoded.
	body, _ := json.Marshal(map[string]string{
		"admin_graphql_api_id": "gid://shopify/Order/" + orderID, "updated_at": updatedAt, "financial_status": "paid",
	})
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	req.Header.Set("X-Shopify-Topic", "orders/paid")
	req.Header.Set("X-Shopify-Shop-Domain", shop)
	req.Header.Set("X-Shopify-Hmac-Sha256", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}
