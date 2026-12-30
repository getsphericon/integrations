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
)

func TestShopifyReadsTheCustomersChangedInAPeriod(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			var filters []any
			client := &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				var request struct {
					Query     string
					Variables map[string]any
				}
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(request.Query, "query: $filter") {
					t.Fatal("the customers are not filtered")
				}
				filters = append(filters, request.Variables["filter"])
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"data":{"customers":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`))}, nil
			})}
			registry := executor.NewRegistry()
			if err := registry.Register(shopify.New(client)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.ImportStreamReader = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			for _, window := range []*v1.ImportReadWindow{
				{UpdatedFrom: "2026-12-01T00:00:00+01:00", UpdatedUntil: "2026-12-02T00:00:00Z"},
				nil,
			} {
				page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
					Account: &v1.Account{
						ProviderId: shopify.ID, SettingsVersion: shopify.SettingsVersion, Id: "sample-store.myshopify.com",
						Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "fixture-access"}},
					},
					StreamId: "customers", SyncMode: "all",
					Window: window,
				})
				if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || !page.GetComplete() {
					t.Fatalf("expected a whole page, issue=%v error=%v", page.GetIssue().GetKind(), err)
				}
			}
			if len(filters) != 2 || filters[0] != "updated_at:>='2026-11-30T23:00:00Z' updated_at:<'2026-12-02T00:00:00Z'" || filters[1] != nil {
				t.Fatalf("unexpected filters %v", filters)
			}
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
				Account: &v1.Account{
					ProviderId: shopify.ID, SettingsVersion: shopify.SettingsVersion, Id: "sample-store.myshopify.com",
					Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "fixture-access"}},
				},
				StreamId: "customers", SyncMode: "all",
				Window: &v1.ImportReadWindow{UpdatedFrom: "2026-12-02T00:00:00Z", UpdatedUntil: "2026-12-01T00:00:00Z"},
			})
			if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("expected a period that ends before it starts to be refused, issue=%v error=%v", page.GetIssue().GetKind(), err)
			}
		})
	}
}

func TestShopifyStreamsDeclareHowOftenTheyAreReadAgain(t *testing.T) {
	intervals := map[string]time.Duration{}
	for _, stream := range shopify.New(nil).Manifest.GetDataSource().GetImportStreams() {
		if stream.GetReadsChanges() {
			intervals[stream.GetId()] = stream.GetReconcileInterval().AsDuration()
		}
	}
	if len(intervals) != 2 || intervals["customers"] != time.Hour || intervals["orders"] != 5*time.Minute {
		t.Fatalf("unexpected intervals %v", intervals)
	}
}
