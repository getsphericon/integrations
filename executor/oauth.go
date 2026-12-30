package executor

import (
	"context"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const oauthTimeout = 10 * time.Second

var oauth = operation[integrations.OAuthExecutor, *v1.OAuthRequest, *v1.OAuthResponse]{
	name: "OAuth", timeout: oauthTimeout,
	of:     func(p integrations.Provider) integrations.OAuthExecutor { return p.OAuth },
	method: integrations.OAuthExecutor.OAuth, rpc: v1.ExecutorV6ServiceClient.OAuth,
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
