package shopify_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/shopify"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestShopifyCustomerPage(t *testing.T) {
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
					request.Variables["after"] != "previous-page" || strings.Contains(request.Query, "paymentMethods") || !strings.Contains(request.Query, "marketingState marketingUpdatedAt") {
					t.Fatal("unexpected customer request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"data":{"customers":{"nodes":[{"id":"gid://shopify/Customer/42","firstName":"Ada","lastName":"Lovelace","defaultEmailAddress":{"emailAddress":"ada@example.com","marketingState":"SUBSCRIBED","marketingUpdatedAt":"2026-05-01T10:00:00Z"},"defaultPhoneNumber":{"phoneNumber":"+12025550144"},"metafields":{"nodes":[{"namespace":"custom","key":"loyalty_tier","type":"single_line_text_field","value":"gold"},{"namespace":"custom","key":"api_token","type":"single_line_text_field","value":"sensitive"},{"namespace":"internal","key":"cart","type":"single_line_text_field","value":"technical"}]}}],"pageInfo":{"hasNextPage":true,"endCursor":"next-page"}}}}`))}, nil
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
				StreamId: "customers", SyncMode: "all",
				Checkpoint: []byte("previous-page"),
			})
			if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || string(page.GetCheckpoint()) != "next-page" || len(page.GetOperations()) != 1 {
				t.Fatalf("expected a customer and continuation, issue=%v error=%v", page.GetIssue().GetKind(), err)
			}
			customer := page.GetOperations()[0].GetCustomer()
			if got := customer.GetEmailSubscription().GetRecordedAt().AsTime(); !got.Equal(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)) {
				t.Fatalf("expected the store’s subscription record, got %v", got)
			}
			if page.GetAccountKey() != "sample-store" || customer.GetExternalId() != "42" || customer.GetFirstName() != "Ada" || customer.GetLastName() != "Lovelace" ||
				customer.GetEmail() != "ada@example.com" || customer.GetPhone() != "+12025550144" ||
				len(customer.GetProperties()) != 1 || customer.GetProperties()["custom.loyalty_tier"].GetStringValue() != "gold" {
				t.Fatal("customer data was not normalized to the expected safe fields")
			}
		})
	}
}

func TestShopifyCustomerEmailSubscription(t *testing.T) {
	recorded := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	for state, want := range map[string]*v1.EmailSubscription{
		"SUBSCRIBED":     {State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, RecordedAt: timestamppb.New(recorded)},
		"UNSUBSCRIBED":   {State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, RecordedAt: timestamppb.New(recorded)},
		"NOT_SUBSCRIBED": nil,
		"PENDING":        nil,
		"INVALID":        nil,
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(state+" "+mode, func(t *testing.T) {
				client := &http.Client{Transport: oauthTransport(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
						`{"data":{"customers":{"nodes":[{"id":"gid://shopify/Customer/42","defaultEmailAddress":{"emailAddress":"ada@example.com","marketingState":"` + state + `","marketingUpdatedAt":"2026-05-01T10:00:00Z"},"metafields":{"nodes":[]}}],"pageInfo":{"hasNextPage":false}}}}`))}, nil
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
					StreamId: "customers", SyncMode: "all",
				})
				if err != nil || len(page.GetOperations()) != 1 {
					t.Fatalf("expected one customer, issue=%v error=%v", page.GetIssue().GetKind(), err)
				}
				if got := page.GetOperations()[0].GetCustomer().GetEmailSubscription(); !proto.Equal(got, want) {
					t.Fatalf("expected %v, got %v", want, got)
				}
			})
		}
	}
}

func TestShopifyCustomerEmailProven(t *testing.T) {
	for name, test := range map[string]struct {
		address string
		proven  bool
	}{
		"confirmed":                  {`"marketingState":"SUBSCRIBED","marketingOptInLevel":"CONFIRMED_OPT_IN"`, true},
		"single opt-in":              {`"marketingState":"SUBSCRIBED","marketingOptInLevel":"SINGLE_OPT_IN"`, false},
		"unknown":                    {`"marketingState":"SUBSCRIBED","marketingOptInLevel":"UNKNOWN"`, false},
		"no level":                   {`"marketingState":"SUBSCRIBED","marketingOptInLevel":null`, false},
		"waiting for the click":      {`"marketingState":"PENDING","marketingOptInLevel":"CONFIRMED_OPT_IN"`, false},
		"unsubscribed":               {`"marketingState":"UNSUBSCRIBED","marketingOptInLevel":"CONFIRMED_OPT_IN"`, false},
		"never subscribed":           {`"marketingState":"NOT_SUBSCRIBED","marketingOptInLevel":"CONFIRMED_OPT_IN"`, false},
		"invalid":                    {`"marketingState":"INVALID","marketingOptInLevel":"CONFIRMED_OPT_IN"`, false},
		"verifiedEmail alone":        {`"marketingState":"NOT_SUBSCRIBED","marketingOptInLevel":null`, false},
		"confirmed, without address": {`"emailAddress":"","marketingState":"SUBSCRIBED","marketingOptInLevel":"CONFIRMED_OPT_IN"`, false},
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
					if query, err := io.ReadAll(req.Body); err != nil || !strings.Contains(string(query), "marketingOptInLevel") {
						t.Error("the opt-in level was not asked for")
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
						`{"data":{"customers":{"nodes":[{"id":"gid://shopify/Customer/42","verifiedEmail":true,"defaultEmailAddress":{"emailAddress":"ada@example.com",` + test.address + `},"metafields":{"nodes":[]}}],"pageInfo":{"hasNextPage":false}}}}`))}, nil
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
					StreamId: "customers", SyncMode: "all",
				})
				if err != nil || len(page.GetOperations()) != 1 {
					t.Fatalf("expected one customer, issue=%v error=%v", page.GetIssue().GetKind(), err)
				}
				if got := page.GetOperations()[0].GetCustomer().GetEmailProven(); got != test.proven {
					t.Fatalf("expected proven %v, got %v", test.proven, got)
				}
			})
		}
	}
}
