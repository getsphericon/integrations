package shopify_test

import (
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

func TestShopifyChecksTheAuthorizedAccount(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://north-store.myshopify.com/admin/api/2026-10/graphql.json" {
					t.Error("the check must go to the authorized store's endpoint")
				}
				if req.Header.Get("X-Shopify-Access-Token") != "example-access" {
					t.Error("the adapter must attach the authorized store's access token")
				}
				body := strings.NewReader(`{"data":{"currentAppInstallation":{"accessScopes":[{"handle":"read_customers"}]}}}`)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
			})}
			registry := executor.NewRegistry()
			if err := registry.Register(shopify.New(client)); err != nil {
				t.Fatal(err)
			}
			var checker integrations.ConnectionChecker = registry
			if mode == "grpc" {
				checker = integrationstest.Remote(t, registry)
			}
			report, err := checker.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{
					ProviderId: shopify.ID, SettingsVersion: 1, Id: "north-store.myshopify.com",
					Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "example-access"}},
				},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("expected the authorized account to be available, access=%v, err=%v", report.GetAccess(), err)
			}
		})
	}
}
