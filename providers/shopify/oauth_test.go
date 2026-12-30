package shopify_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/shopify"
)

type oauthTransport func(*http.Request) (*http.Response, error)

func (f oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestShopifyExchangesOnlyVerifiedCallbacks(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) { testShopifyExchange(t, mode) })
	}
}

func testShopifyExchange(t *testing.T, mode string) {
	t.Helper()
	var calls atomic.Int32
	client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.URL.String() != "https://sample-store.myshopify.com/admin/oauth/access_token" {
			t.Fatalf("unexpected Shopify URL: %v", req.URL)
		}
		if err := req.ParseForm(); err != nil || req.PostForm.Get("expiring") != "1" ||
			req.PostForm.Get("code") != "example-code" || req.PostForm.Get("client_secret") != "example-app-secret" {
			t.Fatal("expected an expiring offline exchange with the configured app")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"access_token":"example-access","refresh_token":"example-refresh","expires_in":3600,"refresh_token_expires_in":7776000,"scope":"read_customers,read_orders"}`))}, nil
	})}
	registry := executor.NewRegistry()
	if err := registry.Register(shopify.New(client)); err != nil {
		t.Fatal(err)
	}
	var executor integrations.OAuthExecutor = registry
	if mode == "grpc" {
		executor = integrationstest.Remote(t, registry)
	}
	query := "code=example-code&shop=sample-store.myshopify.com&state=example-state&timestamp=1800000000"
	mac := hmac.New(sha256.New, []byte("example-app-secret"))
	_, _ = mac.Write([]byte(query))
	request := &v1.OAuthRequest{Account: &v1.Account{
		ProviderId: "shopify", SettingsVersion: 1, Id: "sample-store.myshopify.com",
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id", ClientSecret: "example-app-secret"}},
	},
		Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{CallbackQuery: query + "&hmac=bad", State: "example-state"}}}
	response, err := executor.OAuth(t.Context(), request)
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || calls.Load() != 0 {
		t.Fatalf("unsigned callback reached exchange, issue=%v, calls=%d, err=%v", response.GetIssue().GetKind(), calls.Load(), err)
	}
	request.GetExchange().CallbackQuery = query + "&hmac=" + hex.EncodeToString(mac.Sum(nil))
	response, err = executor.OAuth(t.Context(), request)
	if err != nil || response.GetTokens().GetAccessToken() != "example-access" || response.GetTokens().GetRefreshToken() != "example-refresh" ||
		response.GetTokens().GetExpiresInSeconds() != 3600 || calls.Load() != 1 {
		t.Fatalf("expected expiring offline credentials, calls=%d, err=%v", calls.Load(), err)
	}
}

func TestShopifyAuthorizationURL(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(shopify.New(nil)); err != nil {
		t.Fatal(err)
	}
	request := &v1.OAuthRequest{Account: &v1.Account{
		ProviderId: "shopify", SettingsVersion: 1, Id: "sample-store.myshopify.com",
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id"}},
	},
		Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{
			State: "example-state", RedirectUri: "https://console.example.com/callback",
		}}}
	response, err := registry.OAuth(context.Background(), request)
	redirect, parseErr := url.Parse(response.GetAuthorizationUrl())
	if err != nil || parseErr != nil || redirect.Host != "sample-store.myshopify.com" ||
		redirect.Path != "/admin/oauth/authorize" || redirect.Query().Get("state") != "example-state" ||
		redirect.Query().Get("scope") != "read_customers,read_orders" {
		t.Fatalf("unexpected authorization redirect: %v, %v", redirect, err)
	}
	request.Account.Id = "sample-store.myshopify.com.example.com"
	response, err = registry.OAuth(context.Background(), request)
	if err != nil || response.GetAuthorizationUrl() != "" {
		t.Fatal("accepted an unrelated host")
	}
}

func TestShopifyVerifiesACallbackWithoutExchangingIt(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) { testShopifyVerifyCallback(t, mode) })
	}
}

func testShopifyVerifyCallback(t *testing.T, mode string) {
	t.Helper()
	const shop, secret, state = "sample-store.myshopify.com", "example-app-secret", "example-state"
	var calls atomic.Int32
	registry := executor.NewRegistry()
	if err := registry.Register(shopify.New(&http.Client{Transport: oauthTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("a verification must send nothing")
	})})); err != nil {
		t.Fatal(err)
	}
	var executor integrations.OAuthExecutor = registry
	if mode == "grpc" {
		executor = integrationstest.Remote(t, registry)
	}
	valid := url.Values{"code": {"example-code"}, "shop": {shop}, "state": {state}, "timestamp": {"1800000000"}}
	signed := func(key, value string) string {
		query := maps.Clone(valid)
		if value == "" {
			query.Del(key)
		} else {
			query.Set(key, value)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(query.Encode()))
		return query.Encode() + "&hmac=" + hex.EncodeToString(mac.Sum(nil))
	}
	verify := func(callbackQuery string) *v1.OAuthResponse {
		t.Helper()
		response, err := executor.OAuth(t.Context(), &v1.OAuthRequest{Account: &v1.Account{
			ProviderId: "shopify", SettingsVersion: 1, Id: shop,
			Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id", ClientSecret: secret}},
		},
			Operation: &v1.OAuthRequest_VerifyCallback{VerifyCallback: &v1.OAuthVerifyCallback{State: state, CallbackQuery: callbackQuery}}})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	response := verify(signed("code", "example-code"))
	if !response.GetCallbackVerified() || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || response.GetTokens() != nil {
		t.Fatalf("expected a verified callback and no token, issue=%v", response.GetIssue().GetKind())
	}
	refused := map[string]string{
		"no signature":      valid.Encode(),
		"wrong signature":   valid.Encode() + "&hmac=" + strings.Repeat("0", 64),
		"another shop":      signed("shop", "another-store.myshopify.com"),
		"another state":     signed("state", "another-state"),
		"missing shop":      signed("shop", ""),
		"missing state":     signed("state", ""),
		"missing code":      signed("code", ""),
		"missing timestamp": signed("timestamp", ""),
		"repeated field":    signed("code", "example-code") + "&code=another-code",
	}
	for name, callbackQuery := range refused {
		response := verify(callbackQuery)
		if response.GetCallbackVerified() || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || response.GetTokens() != nil {
			t.Errorf("%s: expected a refusal, issue=%v", name, response.GetIssue().GetKind())
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("a verification reached Shopify %d times", calls.Load())
	}
}

func TestShopifyRefusedCodeAndRefusedAccess(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/admin/oauth/access_token" {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"errors":[{"extensions":{"code":"ACCESS_DENIED"}}]}`))}, nil
			})}
			executor := executorFor(t, mode, client)
			refreshed, err := executor.OAuth(t.Context(), &v1.OAuthRequest{
				Account: &v1.Account{
					ProviderId: shopify.ID, SettingsVersion: 1, Id: "sample-store.myshopify.com",
					Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id", ClientSecret: "example-app-secret"}},
				},
				Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "example-refresh"}},
			})
			if err != nil || refreshed.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("refresh = %v, %v", refreshed, err)
			}
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: shop})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_UNAVAILABLE ||
				report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Errorf("check = %v, %v", report, err)
			}
		})
	}
}
