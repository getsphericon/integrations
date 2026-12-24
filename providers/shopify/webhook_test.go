package shopify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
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
					{Name: "x-shopify-topic", Values: [][]byte{[]byte("orders/paid")}},
				},
			}
			response, err := executor.VerifyCallback(t.Context(), req)
			if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(response.GetBusinessEvents().GetOperations()) != 1 {
				t.Fatalf("expected verified normalized order, outcome=%v error=%v", response.GetOutcome(), err)
			}
			if response.GetBusinessEvents().GetDeliveryId() == "" {
				t.Fatal("missing delivery ID")
			}
			order := response.GetBusinessEvents().GetOperations()[0].GetOrder()
			if order.GetExternalId() != "gid://shopify/Order/42" || order.GetOccurredAt() != "2026-12-16T15:00:00Z" || order.GetUpdatedAt() != "2026-12-16T15:05:00Z" ||
				order.GetLines()[0].GetQuantity() != "2" ||
				order.GetTotal() != "7.5" || order.GetCurrency() != "USD" || order.GetEmail() != "buyer@example.com" ||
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

// An existing subscription of orders/paid alone, with the fields an earlier release asked for, gets
// them and the other topic; asking again writes nothing.
func TestShopifyOrderSubscriptionLifecycle(t *testing.T) {
	const url = "https://app.example.com/hooks/commerce/example-key"
	type subscription struct {
		ID            string   `json:"id"`
		URI           string   `json:"uri"`
		Topic         string   `json:"topic"`
		IncludeFields []string `json:"includeFields"`
	}
	for _, mode := range []string{"embedded", "grpc"} {
		for name, existing := range map[string]bool{"new": false, "of one topic": true} {
			t.Run(mode+" "+name, func(t *testing.T) {
				stored := []subscription{{ID: "gid://shopify/WebhookSubscription/100", URI: "https://other.example.com/hook", Topic: "ORDERS_PAID"}}
				if existing {
					stored = append(stored, subscription{ID: "gid://shopify/WebhookSubscription/8", URI: url, Topic: "ORDERS_PAID",
						IncludeFields: []string{"admin_graphql_api_id", "line_items"}})
				}
				var writes []string
				next := 8
				client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "fixture.myshopify.com" || req.Header.Get("X-Shopify-Access-Token") != "fixture-access" {
						t.Fatal("subscription request lacked store authorization")
					}
					var operation struct {
						Query     string
						Variables struct {
							ID, Topic    string
							Subscription subscription
						}
					}
					if err := json.NewDecoder(req.Body).Decode(&operation); err != nil {
						t.Fatal(err)
					}
					variables := operation.Variables
					answer := func(name string, value any) (*http.Response, error) {
						body, _ := json.Marshal(map[string]any{"data": map[string]any{name: value}})
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
					}
					written := func(id string) map[string]any {
						return map[string]any{"webhookSubscription": map[string]any{"id": id}}
					}
					switch {
					case strings.Contains(operation.Query, "webhookSubscriptionCreate"):
						next++
						created := variables.Subscription
						created.ID, created.Topic = fmt.Sprintf("gid://shopify/WebhookSubscription/%d", next), variables.Topic
						stored = append(stored, created)
						writes = append(writes, "create "+variables.Topic)
						return answer("webhookSubscriptionCreate", written(created.ID))
					case strings.Contains(operation.Query, "webhookSubscriptionUpdate"):
						for i := range stored {
							if stored[i].ID == variables.ID {
								stored[i].IncludeFields = variables.Subscription.IncludeFields
							}
						}
						writes = append(writes, "update "+variables.ID)
						return answer("webhookSubscriptionUpdate", written(variables.ID))
					case strings.Contains(operation.Query, "webhookSubscriptionDelete"):
						stored = slices.DeleteFunc(stored, func(s subscription) bool { return s.ID == variables.ID })
						writes = append(writes, "delete "+variables.ID)
						return answer("webhookSubscriptionDelete", map[string]any{"deletedWebhookSubscriptionId": variables.ID})
					default:
						return answer("webhookSubscriptions", map[string]any{"nodes": stored})
					}
				})}
				registry := integrations.NewRegistry()
				if err := registry.Register(shopify.New(client)); err != nil {
					t.Fatal(err)
				}
				var executor integrations.TopicSubscriber = registry
				if mode == "grpc" {
					executor = integrationstest.Remote(t, registry).(integrations.TopicSubscriber)
				}
				set := func(active bool) {
					result, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
						ProviderId: shopify.ID, SettingsVersion: 1, AccountId: "fixture.myshopify.com", TopicId: "orders",
						Oauth: &v1.OAuthConnection{AccessToken: "fixture-access"}, Url: url, Active: active,
					})
					if err != nil || result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
						t.Fatalf("set active=%v failed, issue=%v error=%v", active, result.GetIssue(), err)
					}
				}
				set(true)
				set(true)
				want := []string{"create ORDERS_PAID", "create ORDERS_UPDATED"}
				if existing {
					want = []string{"update gid://shopify/WebhookSubscription/8", "create ORDERS_UPDATED"}
				}
				if !slices.Equal(writes, want) {
					t.Fatalf("writes = %v", writes)
				}
				for _, kept := range stored[1:] {
					for _, field := range []string{"updated_at", "cancelled_at", "refunds"} {
						if !slices.Contains(kept.IncludeFields, field) {
							t.Errorf("%s lacks %s", kept.Topic, field)
						}
					}
				}
				set(false)
				set(false)
				if len(stored) != 1 || len(writes) != 4 {
					t.Errorf("release left %v after %v", stored, writes)
				}
			})
		}
	}
}

// The request a caller's tests build is one the adapter takes for a paid order.
func TestShopifyPaidOrderFixture(t *testing.T) {
	const secret, url = "fixture-callback-secret", "https://app.example.com/hooks/commerce/fixture-key"
	fixture := integrationstest.ShopifyPaidOrder(t.Context(), url, secret, "fixture.myshopify.com", "42", "7.50", "2026-12-16T10:00:00Z", "buyer@example.com")
	body, err := io.ReadAll(fixture.Body)
	if err != nil {
		t.Fatal(err)
	}
	request := &v1.VerifyCallbackRequest{
		ProviderId: shopify.ID, SettingsVersion: 1, Method: fixture.Method, Body: body, Url: url,
		Oauth: &v1.OAuthCallback{Account: "fixture.myshopify.com", ClientSecret: secret, ExpectedUrl: url},
	}
	for name, values := range fixture.Header {
		request.Headers = append(request.Headers, &v1.CallbackHeader{Name: name, Values: [][]byte{[]byte(values[0])}})
	}
	response, err := shopify.New(nil).VerifyCallback(t.Context(), request)
	if err != nil || response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
		t.Fatalf("outcome = %v, %v", response.GetOutcome(), err)
	}
}
