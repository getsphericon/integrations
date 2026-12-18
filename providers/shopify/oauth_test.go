package shopify_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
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
	registry := integrations.NewRegistry()
	if err := registry.Register(shopify.New(client)); err != nil {
		t.Fatal(err)
	}
	var executor integrations.OAuthExecutor = registry
	if mode == "grpc" {
		executor = integrationstest.Remote(t, registry).(integrations.OAuthExecutor)
	}
	query := "code=example-code&shop=sample-store.myshopify.com&state=example-state&timestamp=1800000000"
	mac := hmac.New(sha256.New, []byte("example-app-secret"))
	_, _ = mac.Write([]byte(query))
	request := &v1.OAuthRequest{ProviderId: "shopify", SettingsVersion: 1, Account: "sample-store.myshopify.com",
		ClientId: "example-app-id", ClientSecret: "example-app-secret",
		Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{CallbackQuery: query + "&hmac=bad", State: "example-state"}}}
	response, err := executor.OAuth(t.Context(), request)
	if err != nil || response.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || calls.Load() != 0 {
		t.Fatalf("unsigned callback reached exchange, issue=%v, calls=%d, err=%v", response.GetIssue(), calls.Load(), err)
	}
	request.GetExchange().CallbackQuery = query + "&hmac=" + hex.EncodeToString(mac.Sum(nil))
	response, err = executor.OAuth(t.Context(), request)
	if err != nil || response.GetTokens().GetAccessToken() != "example-access" || response.GetTokens().GetRefreshToken() != "example-refresh" ||
		response.GetTokens().GetExpiresInSeconds() != 3600 || calls.Load() != 1 {
		t.Fatalf("expected expiring offline credentials, calls=%d, err=%v", calls.Load(), err)
	}
}

func TestShopifyAuthorizationURL(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(shopify.New(nil)); err != nil {
		t.Fatal(err)
	}
	request := &v1.OAuthRequest{ProviderId: "shopify", SettingsVersion: 1, Account: "sample-store.myshopify.com",
		ClientId: "example-app-id", Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{
			State: "example-state", RedirectUri: "https://console.example.com/callback",
		}}}
	response, err := registry.OAuth(context.Background(), request)
	redirect, parseErr := url.Parse(response.GetAuthorizationUrl())
	if err != nil || parseErr != nil || redirect.Host != "sample-store.myshopify.com" ||
		redirect.Path != "/admin/oauth/authorize" || redirect.Query().Get("state") != "example-state" ||
		redirect.Query().Get("scope") != "read_customers,read_orders" {
		t.Fatalf("unexpected authorization redirect: %v, %v", redirect, err)
	}
	request.Account = "sample-store.myshopify.com.example.com"
	response, err = registry.OAuth(context.Background(), request)
	if err != nil || response.GetAuthorizationUrl() != "" {
		t.Fatal("accepted an unrelated host")
	}
}
