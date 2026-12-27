package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// MaxEventSourceOperations bounds the number of items in a single delivery.
const MaxEventSourceOperations = 100

// EventSourceNormalizer normalizes an authenticated body without access to
// the caller's Key, Workspace, source state or trust declaration.
type EventSourceNormalizer interface {
	NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error)
}

func (r *Registry) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validEventSourceRequest(req) {
		return unsupportedEventSource(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	normalizer, ok := entry.provider.(EventSourceNormalizer)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) ||
		entry.manifest.GetDataSource().GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED {
		return unsupportedEventSource(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "NormalizeEventSource", req, normalizer.NormalizeEventSource)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil || !validOrders(result.GetResults()) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if !validEventSourceRequest(req) {
		return unsupportedEventSource(), nil
	}
	result, err := r.client.NormalizeEventSource(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validOrders(result.GetResults()) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (s *server) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	normalizer, ok := s.executor.(EventSourceNormalizer)
	if !ok {
		return unsupportedEventSource(), nil
	}
	result, err := normalizer.NormalizeEventSource(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validEventSourceRequest(req *v1.NormalizeEventSourceRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedEventSource() *v1.NormalizeEventSourceResponse {
	return &v1.NormalizeEventSourceResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
