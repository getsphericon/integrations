package integrationstest

import (
	"context"
	"fmt"
	"sync"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// KeyedFeedID names the KeyedFeed provider.
const KeyedFeedID = "fixture-keyed-feed"

// The keys KeyedFeed issues tokens for.
const (
	KeyedFeedClientID     = "example-client"
	KeyedFeedClientSecret = "fixture-secret"
)

// KeyedFeed is ChangingFeed for an account that authorizes by keys of its own. An access token works
// until it is refreshed, revoked or ended, and so does its refresh token.
type KeyedFeed struct {
	ChangingFeed

	// Limit is how many tokens the account has at once; zero sets none.
	Limit int
	// NoRefresh issues tokens that cannot be refreshed.
	NoRefresh bool

	tokensMu sync.Mutex
	issued   int
	live     map[string]string // access token to its refresh token
}

// Issued is how many tokens the keys and the refreshes brought.
func (f *KeyedFeed) Issued() int {
	f.tokensMu.Lock()
	defer f.tokensMu.Unlock()
	return f.issued
}

// EndTokens ends every token of the account, as its owner does at the service.
func (f *KeyedFeed) EndTokens() {
	f.tokensMu.Lock()
	defer f.tokensMu.Unlock()
	f.live = nil
}

func (f *KeyedFeed) Provider() integrations.Provider {
	return integrations.Provider{Manifest: f.Manifest(), OAuth: f, ImportStreams: f, Options: f, Connection: f}
}

func (f *KeyedFeed) Manifest() *v1.ProviderManifest {
	manifest := f.ChangingFeed.Manifest()
	manifest.ProviderId = KeyedFeedID
	manifest.DisplayName = "Example Keyed Feed"
	manifest.AccountSchemaJson = `{"type":"object","additionalProperties":false,"x-identity":["clientId"],"required":["clientId","clientSecret"],"properties":{"clientId":{"type":"string","title":"Client ID","minLength":1},"clientSecret":{"type":"string","title":"Client secret","minLength":1,"writeOnly":true}}}`
	manifest.Oauth = &v1.OAuthSetup{Grant: v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS}
	return manifest
}

func (f *KeyedFeed) OAuth(_ context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	f.tokensMu.Lock()
	defer f.tokensMu.Unlock()
	if revoke := req.GetRevoke(); revoke != nil {
		delete(f.live, revoke.GetAccessToken())
		return &v1.OAuthResponse{}, nil
	}
	client := req.GetAccount().GetOauthClient()
	if req.GetAccount().GetId() != KeyedFeedClientID || client.GetClientId() != KeyedFeedClientID || client.GetClientSecret() != KeyedFeedClientSecret {
		return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if refresh := req.GetRefresh(); refresh != nil {
		access, ok := f.accessOf(refresh.GetRefreshToken())
		if !ok {
			return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
		}
		delete(f.live, access)
	} else if f.Limit != 0 && len(f.live) >= f.Limit {
		return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	return &v1.OAuthResponse{Tokens: f.issue()}, nil
}

func (f *KeyedFeed) accessOf(refreshToken string) (string, bool) {
	for access, refresh := range f.live {
		if refresh != "" && refresh == refreshToken {
			return access, true
		}
	}
	return "", false
}

func (f *KeyedFeed) issue() *v1.OAuthTokens {
	f.issued++
	tokens := &v1.OAuthTokens{AccessToken: fmt.Sprintf("fixture-access-%d", f.issued), ExpiresInSeconds: 86400}
	if !f.NoRefresh {
		tokens.RefreshToken = fmt.Sprintf("fixture-refresh-%d", f.issued)
		tokens.RefreshExpiresInSeconds = 30 * 86400
	}
	if f.live == nil {
		f.live = map[string]string{}
	}
	f.live[tokens.GetAccessToken()] = tokens.GetRefreshToken()
	return tokens
}

func (f *KeyedFeed) admits(account *v1.Account) bool {
	f.tokensMu.Lock()
	defer f.tokensMu.Unlock()
	_, live := f.live[account.GetOauth().GetAccessToken()]
	return live && account.GetId() == KeyedFeedClientID
}

func (f *KeyedFeed) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if !f.admits(req.GetAccount()) {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}, nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: KeyedFeedClientID}, nil
}

func (f *KeyedFeed) ReadImportPage(_ context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if !f.admits(req.GetAccount()) {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	return f.page(req)
}
