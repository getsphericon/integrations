package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// OAuthExecutor performs provider-specific OAuth operations.
type OAuthExecutor interface {
	OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error)
}

const oauthTimeout = 10 * time.Second

func (r *Registry) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOAuthRequest(req) {
		return unsupportedOAuth(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	executor, ok := entry.provider.(OAuthExecutor)
	if !ok || !offersOAuth(entry.manifest, req) || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unsupportedOAuth(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "OAuth", req, executor.OAuth)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	if !validOAuthRequest(req) {
		return unsupportedOAuth(), nil
	}
	result, err := r.client.OAuth(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	executor, ok := s.executor.(OAuthExecutor)
	if !ok {
		return unsupportedOAuth(), nil
	}
	result, err := executor.OAuth(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validOAuthRequest(req *v1.OAuthRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccount() == "" ||
		req.GetOperation() == nil || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

// offersOAuth says whether the Provider grants an authorization by the operation of req. A refresh and
// a revocation are of either grant.
func offersOAuth(manifest *v1.ProviderManifest, req *v1.OAuthRequest) bool {
	if manifest.GetOauth() == nil {
		return false
	}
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

func unsupportedOAuth() *v1.OAuthResponse {
	return &v1.OAuthResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
