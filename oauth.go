package integrations

import (
	"context"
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
	if !ok || entry.manifest.GetOauth() == nil || entry.manifest.GetSettingsVersion() != req.GetSettingsVersion() {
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

func unsupportedOAuth() *v1.OAuthResponse {
	return &v1.OAuthResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
