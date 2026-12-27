package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// OAuthExecutor performs provider-specific OAuth operations.
type OAuthExecutor interface {
	OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error)
}

const oauthTimeout = 10 * time.Second

var oauth = operation[OAuthExecutor, *v1.OAuthRequest, *v1.OAuthResponse]{
	name: "OAuth", timeout: oauthTimeout,
	of:     func(p Provider) OAuthExecutor { return p.OAuth },
	method: OAuthExecutor.OAuth, rpc: v1.ExecutorV6ServiceClient.OAuth,
	declared: func(manifest *v1.ProviderManifest) bool { return manifest.GetOauth() != nil },
	accepts:  offersOAuth,
	refuse:   withIssue(func(issue *v1.Issue) *v1.OAuthResponse { return &v1.OAuthResponse{Issue: issue} }),
	check:    invalidUnless(func(req *v1.OAuthRequest) bool { return req.GetAccount() != "" && req.GetOperation() != nil }),
}

func (r *Registry) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return oauth.run(ctx, r, req)
}

func (r *remote) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return oauth.call(ctx, r, req)
}

func (s *server) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return oauth.serve(ctx, s.executor, req)
}

// offersOAuth says whether the Provider grants an authorization by the operation of req. A refresh and
// a revocation are of either grant.
func offersOAuth(manifest *v1.ProviderManifest, req *v1.OAuthRequest) bool {
	byKeys := manifest.GetOauth().GetGrant() == v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS
	switch req.GetOperation().(type) {
	case *v1.OAuthRequest_ClientCredentials:
		return byKeys
	case *v1.OAuthRequest_Begin, *v1.OAuthRequest_VerifyCallback, *v1.OAuthRequest_Exchange:
		return !byKeys
	default:
		return true
	}
}

// The account settings of a Provider that authorizes by the account's own keys.
const (
	clientIDSetting     = "clientId"
	clientSecretSetting = "clientSecret"
)

// validateOAuthSetup refuses a grant by keys whose account schema does not say which settings the
// keys are, or that offers what only a member's authorization has.
func validateOAuthSetup(manifest *v1.ProviderManifest) error {
	setup := manifest.GetOauth()
	switch setup.GetGrant() {
	case v1.OAuthGrant_O_AUTH_GRANT_UNSPECIFIED:
		return nil
	case v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS:
	default:
		return errors.New("invalid OAuth grant")
	}
	if setup.GetSupportsPkce() || setup.GetSupportsIncrementalScopes() || setup.GetUnsignedCallback() {
		return errors.New("a grant by client credentials has no PKCE, no incremental scopes and no callback")
	}
	var schema struct {
		Identity   []string `json:"x-identity"`
		Required   []string `json:"required"`
		Properties map[string]struct {
			WriteOnly bool `json:"writeOnly"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &schema); err != nil {
		return errors.New("a grant by client credentials requires an account schema")
	}
	id, hasID := schema.Properties[clientIDSetting]
	secret, hasSecret := schema.Properties[clientSecretSetting]
	if !hasID || id.WriteOnly || !hasSecret || !secret.WriteOnly || !slices.Equal(schema.Identity, []string{clientIDSetting}) ||
		!slices.Contains(schema.Required, clientIDSetting) || !slices.Contains(schema.Required, clientSecretSetting) {
		return errors.New("a grant by client credentials requires clientId, the identity, and a writeOnly clientSecret")
	}
	return nil
}
