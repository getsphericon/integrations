package integrations

import (
	"context"
	"time"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// OptionLister reads account-bound setup choices without changing external
// state. Implementations must check dependency values and account authorization
// for exact lookups as well as for search. Page tokens must be valid only for
// the account, source, dependencies and search that issued them.
type OptionLister interface {
	ListOptions(context.Context, *integrationv1.ListOptionsRequest) (*integrationv1.ListOptionsResponse, error)
}

const optionsTimeout = 5 * time.Second

func (r *Registry) ListOptions(ctx context.Context, req *integrationv1.ListOptionsRequest) (*integrationv1.ListOptionsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, optionsTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOptionsRequest(req) {
		return unavailableOptions(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	lister, ok := entry.provider.(OptionLister)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unavailableOptions(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ListOptions", req, lister.ListOptions)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ListOptions(ctx context.Context, req *integrationv1.ListOptionsRequest) (*integrationv1.ListOptionsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, optionsTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOptionsRequest(req) {
		return unavailableOptions(), nil
	}
	result, err := r.client.ListOptions(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) ListOptions(ctx context.Context, req *integrationv1.ListOptionsRequest) (*integrationv1.ListOptionsResponse, error) {
	lister, ok := s.executor.(OptionLister)
	if !ok {
		return unavailableOptions(), nil
	}
	result, err := lister.ListOptions(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validOptionsRequest(req *integrationv1.ListOptionsRequest) bool {
	if req.GetProviderId() == "" || req.GetSource() == "" || req.GetSettingsVersion() == 0 ||
		(req.GetSelectedValue() != "" && (req.GetPageToken() != "" || req.GetSearch() != "")) ||
		proto.Size(req) > 32<<10 {
		return false
	}
	// Marshal validates UTF-8 before either executor calls the provider.
	_, err := proto.Marshal(req)
	return err == nil
}

func unavailableOptions() *integrationv1.ListOptionsResponse {
	return &integrationv1.ListOptionsResponse{Issue: &integrationv1.Issue{Kind: integrationv1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
