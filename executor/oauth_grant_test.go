package executor_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/samber/lo"
)

const keysSchema = `{"x-identity":["clientId"],"required":["clientId","clientSecret"],"properties":{"clientId":{"type":"string"},"clientSecret":{"type":"string","writeOnly":true}}}`

// grantProvider answers every OAuth operation that reaches it.
type grantProvider struct {
	setup  *v1.OAuthSetup
	schema string
}

func (p grantProvider) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), OAuth: p}
}

func (p grantProvider) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "grants", DisplayName: "Grants", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{}, AccountSchemaJson: p.schema, Oauth: p.setup,
	}
}

func (grantProvider) OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return &v1.OAuthResponse{Tokens: &v1.OAuthTokens{AccessToken: "token"}}, nil
}

func TestAProviderAnswersOnlyTheOperationsOfItsGrant(t *testing.T) {
	operations := map[string]*v1.OAuthRequest{
		"begin":              {Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{}}},
		"verify callback":    {Operation: &v1.OAuthRequest_VerifyCallback{VerifyCallback: &v1.OAuthVerifyCallback{}}},
		"exchange":           {Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{}}},
		"client credentials": {Operation: &v1.OAuthRequest_ClientCredentials{ClientCredentials: &v1.OAuthClientCredentials{}}},
		"refresh":            {Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{}}},
		"revoke":             {Operation: &v1.OAuthRequest_Revoke{Revoke: &v1.OAuthRevoke{}}},
	}
	for name, tc := range map[string]struct {
		grant   v1.OAuthGrant
		refused []string
	}{
		"a member's authorization": {v1.OAuthGrant_O_AUTH_GRANT_UNSPECIFIED, []string{"client credentials"}},
		"the account's keys":       {v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS, []string{"begin", "verify callback", "exchange"}},
	} {
		registry := executor.NewRegistry()
		if err := registry.Register(grantProvider{&v1.OAuthSetup{Grant: tc.grant}, keysSchema}.provider()); err != nil {
			t.Fatal(err)
		}
		want := lo.SliceToMap(tc.refused, func(operation string) (string, bool) { return operation, true })
		for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
			for operation, req := range operations {
				req.Account = &v1.Account{
					ProviderId: "grants", SettingsVersion: 1, Id: "account",
					Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{}},
				}
				response, err := executor.OAuth(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if refused := response.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSUPPORTED; refused != want[operation] {
					t.Errorf("%s, %s, %s: refused=%v", name, mode, operation, refused)
				}
			}
		}
	}
}

func TestRegistrationRefusesAGrantByKeysThatNamesNoKeys(t *testing.T) {
	keys := v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS
	for name, tc := range map[string]struct {
		provider grantProvider
		refused  bool
	}{
		"both keys":            {grantProvider{&v1.OAuthSetup{Grant: keys}, keysSchema}, false},
		"a member's":           {grantProvider{&v1.OAuthSetup{}, `{}`}, false},
		"no schema":            {grantProvider{&v1.OAuthSetup{Grant: keys}, ""}, true},
		"PKCE":                 {grantProvider{&v1.OAuthSetup{Grant: keys, SupportsPkce: true}, keysSchema}, true},
		"incremental scopes":   {grantProvider{&v1.OAuthSetup{Grant: keys, SupportsIncrementalScopes: true}, keysSchema}, true},
		"an unsigned callback": {grantProvider{&v1.OAuthSetup{Grant: keys, UnsignedCallback: true}, keysSchema}, true},
		"an unknown grant":     {grantProvider{&v1.OAuthSetup{Grant: 99}, keysSchema}, true},
		"a secret shown":       {grantProvider{&v1.OAuthSetup{Grant: keys}, `{"x-identity":["clientId"],"required":["clientId","clientSecret"],"properties":{"clientId":{},"clientSecret":{}}}`}, true},
		"a secret left out":    {grantProvider{&v1.OAuthSetup{Grant: keys}, `{"x-identity":["clientId"],"required":["clientId"],"properties":{"clientId":{},"clientSecret":{"writeOnly":true}}}`}, true},
		"another identity":     {grantProvider{&v1.OAuthSetup{Grant: keys}, `{"x-identity":["team"],"required":["clientId","clientSecret","team"],"properties":{"team":{},"clientId":{},"clientSecret":{"writeOnly":true}}}`}, true},
		"an ID that is secret": {grantProvider{&v1.OAuthSetup{Grant: keys}, `{"x-identity":["clientId"],"required":["clientId","clientSecret"],"properties":{"clientId":{"writeOnly":true},"clientSecret":{"writeOnly":true}}}`}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := executor.NewRegistry().Register(tc.provider.provider()); (err != nil) != tc.refused {
				t.Fatalf("refused=%v, got %v", tc.refused, err)
			}
		})
	}
}
