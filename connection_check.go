package integrations

import (
	"context"
	"time"
	"unicode/utf8"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ConnectionChecker inspects the account without sending messages or changing
// external state. Registry and NewRemote both implement this optional operation.
type ConnectionChecker interface {
	CheckConnection(context.Context, *integrationv1.CheckConnectionRequest) (*integrationv1.CheckConnectionResponse, error)
}

const connectionCheckTimeout = 5 * time.Second

func (r *Registry) CheckConnection(ctx context.Context, req *integrationv1.CheckConnectionRequest) (*integrationv1.CheckConnectionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, connectionCheckTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validConnectionCheck(req) {
		return unsupportedConnectionCheck(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	checker, ok := entry.provider.(ConnectionChecker)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unsupportedConnectionCheck(), nil
	}
	report, err := observeProviderCall(ctx, r, entry, "CheckConnection", req, checker.CheckConnection)
	return report, safeOperationError(err)
}

func (r *remote) CheckConnection(ctx context.Context, req *integrationv1.CheckConnectionRequest) (*integrationv1.CheckConnectionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, connectionCheckTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validConnectionCheck(req) {
		return unsupportedConnectionCheck(), nil
	}
	report, err := r.client.CheckConnection(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return report, nil
}

func (s *server) CheckConnection(ctx context.Context, req *integrationv1.CheckConnectionRequest) (*integrationv1.CheckConnectionResponse, error) {
	checker, ok := s.executor.(ConnectionChecker)
	if !ok {
		return unsupportedConnectionCheck(), nil
	}
	report, err := checker.CheckConnection(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return report, nil
}

func validConnectionCheck(req *integrationv1.CheckConnectionRequest) bool {
	if req.GetProviderId() == "" || !utf8.ValidString(req.GetProviderId()) || req.GetSettingsVersion() == 0 {
		return false
	}
	settings := req.GetCredentials()
	if oauth := req.GetOauth(); oauth != nil {
		if len(settings) != 0 || !utf8.ValidString(oauth.GetAccount()) || !utf8.ValidString(oauth.GetAccessToken()) {
			return false
		}
		settings = oauth.GetSettings()
	}
	for name, value := range settings {
		if !utf8.ValidString(name) || !utf8.ValidString(value) {
			return false
		}
	}
	return true
}

func unsupportedConnectionCheck() *integrationv1.CheckConnectionResponse {
	return &integrationv1.CheckConnectionResponse{
		Access: integrationv1.CheckState_CHECK_STATE_UNKNOWN,
		Issue:  &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_UNSUPPORTED},
	}
}
