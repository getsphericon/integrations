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

// ShopifyPaidOrder supplies the request sent by Shopify for a paid order fixture.
// The adapter names a delivery by the order it carries, so another total is another delivery.
func ShopifyPaidOrder(ctx context.Context, target, secret, shop, orderID, total, occurredAt, email string) *http.Request {
	body := fmt.Sprintf(`{"admin_graphql_api_id":%q,"processed_at":%q,"updated_at":%q,"currency":"USD","total_price":%q,"email":%q,"financial_status":"paid","line_items":[]}`,
		"gid://shopify/Order/"+orderID, occurredAt, occurredAt, total, email)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("X-Shopify-Topic", "orders/paid")
	req.Header.Set("X-Shopify-Shop-Domain", shop)
	req.Header.Set("X-Shopify-Hmac-Sha256", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}
