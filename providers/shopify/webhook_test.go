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
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/shopify"
)

func TestShopifyPaidOrderCallback(t *testing.T) {
	const original = `{"id":42,"admin_graphql_api_id":"gid://shopify/Order/42","processed_at":"2026-12-16T10:00:00-05:00","updated_at":"2026-12-16T10:05:00-05:00","currency":"USD","total_price":"7.50","email":"buyer@example.com","financial_status":"paid","line_items":[{"product_id":23,"variant_id":7,"title":"Tea","sku":"TEA","quantity":2,"price":"3.75"}]}`
	const secret = "fixture-callback-secret"
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(original))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			registry := integrations.NewRegistry()
			if err := registry.Register(shopify.New(nil)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.CallbackExecutor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry).(integrations.CallbackExecutor)
			}
			req := &v1.VerifyCallbackRequest{
				ProviderId: shopify.ID, SettingsVersion: 1, Method: http.MethodPost, Body: []byte(original),
				Url: "https://app.example.com/hooks/commerce/fixture-key",
				Oauth: &v1.OAuthCallback{
					Account: "fixture.myshopify.com", ClientSecret: secret,
					ExpectedUrl: "https://app.example.com/hooks/commerce/fixture-key",
				},
				Headers: []*v1.CallbackHeader{
					{Name: "x-shopify-hmac-sha256", Values: [][]byte{[]byte(sig)}},
					{Name: "x-shopify-shop-domain", Values: [][]byte{[]byte("fixture.myshopify.com")}},
					{Name: "x-shopify-event-id", Values: [][]byte{[]byte("delivery-42")}},
					{Name: "x-shopify-topic", Values: [][]byte{[]byte("orders/paid")}},
				},
			}
			response, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(response.GetBusinessEvents().GetOperations()) != 1 {
				t.Fatalf("expected verified normalized order, outcome=%v error=%v", response.GetOutcome(), err)
			}
			if response.GetBusinessEvents().GetDeliveryId() != "delivery-42" {
				t.Fatal("missing delivery ID")
			}
			order := response.GetBusinessEvents().GetOperations()[0].GetOrder()
			if order.GetExternalId() != "gid://shopify/Order/42" || order.GetOccurredAt() != "2026-12-16T15:00:00Z" || order.GetUpdatedAt() != "2026-12-16T15:05:00Z" ||
				order.GetLines()[0].GetQuantity() != "2" ||
				order.GetTotal() != "7.50" || order.GetCurrency() != "USD" || order.GetEmail() != "buyer@example.com" ||
				len(order.GetLines()) != 1 || order.GetLines()[0].GetProductId() != "gid://shopify/Product/23" {
				t.Fatal("unexpected order")
			}
			req.Headers[1].Values[0] = []byte("other.myshopify.com")
			response, err = executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Fatalf("expected store mismatch refusal, outcome=%v error=%v", response.GetOutcome(), err)
			}
			req.Headers[1].Values[0] = []byte("fixture.myshopify.com")
			req.Body = append(req.Body, '\n')
			response, err = executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Fatalf("expected changed bytes refusal, outcome=%v error=%v", response.GetOutcome(), err)
			}
		})
	}
}

func TestShopifyOrderSubscriptionLifecycle(t *testing.T) {
	const url = "https://app.example.com/hooks/commerce/example-key"
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var created, deleted bool
			client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "fixture.myshopify.com" || req.Header.Get("X-Shopify-Access-Token") != "fixture-access" {
					t.Fatal("subscription request lacked store authorization")
				}
				var operation struct {
					Query     string
					Variables map[string]any
				}
				if err := json.NewDecoder(req.Body).Decode(&operation); err != nil {
					t.Fatal(err)
				}
				var body string
				switch {
				case strings.Contains(operation.Query, "webhookSubscriptionCreate"):
					if created || operation.Variables["uri"] != url {
						t.Error("unexpected create")
					}
					created = true
					body = `{"data":{"webhookSubscriptionCreate":{"webhookSubscription":{"id":"gid://shopify/WebhookSubscription/8"}}}}`
				case strings.Contains(operation.Query, "webhookSubscriptionDelete"):
					if operation.Variables["id"] != "gid://shopify/WebhookSubscription/8" {
						t.Error("release touched another subscription")
					}
					deleted = true
					body = `{"data":{"webhookSubscriptionDelete":{"deletedWebhookSubscriptionId":"gid://shopify/WebhookSubscription/8"}}}`
				default:
					nodes := `[{"id":"gid://shopify/WebhookSubscription/100","uri":"https://other.example.com/hook","topic":"ORDERS_PAID"}`
					if created && !deleted {
						nodes += `,{"id":"gid://shopify/WebhookSubscription/8","uri":"` + url + `","topic":"ORDERS_PAID"}`
					}
					body = `{"data":{"webhookSubscriptions":{"nodes":` + nodes + `]}}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			registry := integrations.NewRegistry()
			if err := registry.Register(shopify.New(client)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.TopicSubscriber = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry).(integrations.TopicSubscriber)
			}
			request := &v1.TopicSubscriptionRequest{
				ProviderId: shopify.ID, SettingsVersion: 1, AccountId: "fixture.myshopify.com", TopicId: "orders",
				Oauth: &v1.OAuthConnection{AccessToken: "fixture-access"}, Url: url, Active: true,
			}
			for _, active := range []bool{true, true, false, false} {
				request.Active = active
				result, err := executor.SetTopicSubscription(t.Context(), request)
				if err != nil || result == nil || result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
					t.Fatalf("set active=%v failed, issue=%v error=%v", active, result.GetIssue(), err)
				}
			}
			if !created || !deleted {
				t.Fatal("subscription was not created and released")
			}
		})
	}
}
