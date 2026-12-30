package integrationstest_test

import (
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestAnAccountAuthorizesByItsOwnKeys(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			feed := &integrationstest.KeyedFeed{Limit: 1}
			feed.RecordEvent("lead-1", "ada@example.com", "Lead submitted", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			registry := executor.NewRegistry()
			if err := registry.Register(feed.Provider()); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			oauth := func(secret string, req *v1.OAuthRequest) *v1.OAuthResponse {
				t.Helper()
				req.Account = &v1.Account{
					ProviderId: integrationstest.KeyedFeedID, SettingsVersion: 1, Id: integrationstest.KeyedFeedClientID,
					Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: integrationstest.KeyedFeedClientID, ClientSecret: secret}},
				}
				response, err := executor.OAuth(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				return response
			}
			byKeys := func(secret string) *v1.OAuthResponse {
				return oauth(secret, &v1.OAuthRequest{Operation: &v1.OAuthRequest_ClientCredentials{ClientCredentials: &v1.OAuthClientCredentials{}}})
			}
			read := func(token string) *v1.ReadImportPageResponse {
				t.Helper()
				page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
					Account: &v1.Account{
						ProviderId: integrationstest.KeyedFeedID, SettingsVersion: 1, Id: integrationstest.KeyedFeedClientID,
						Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: token}},
					},
					StreamId: integrationstest.ChangingFeedHistory, SyncMode: "all",
				})
				if err != nil {
					t.Fatal(err)
				}
				return page
			}

			if issue := byKeys("wrong").GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Fatalf("a wrong secret: %v", issue)
			}
			first := byKeys(integrationstest.KeyedFeedClientSecret).GetTokens()
			if page := read(first.GetAccessToken()); page.GetOperations()[0].GetEvent().GetMessageId() != "lead-1" {
				t.Fatalf("read by a token of the keys: %v", page)
			}
			if issue := byKeys(integrationstest.KeyedFeedClientSecret).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Fatalf("a token over the limit: %v", issue)
			}
			refresh := &v1.OAuthRequest{Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: first.GetRefreshToken()}}}
			second := oauth(integrationstest.KeyedFeedClientSecret, refresh).GetTokens()
			if issue := read(first.GetAccessToken()).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Fatalf("read by a refreshed token: %v", issue)
			}
			if page := read(second.GetAccessToken()); !page.GetComplete() {
				t.Fatalf("read by the token of a refresh: %v", page)
			}
			feed.EndTokens()
			if issue := oauth(integrationstest.KeyedFeedClientSecret, &v1.OAuthRequest{Operation: &v1.OAuthRequest_Refresh{
				Refresh: &v1.OAuthRefresh{RefreshToken: second.GetRefreshToken()},
			}}).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Fatalf("a refresh of an ended token: %v", issue)
			}
		})
	}
}
