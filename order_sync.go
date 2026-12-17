package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// OrderReader reads an account-bound page of historical orders without modifying provider state.
type OrderReader interface {
	ListOrders(context.Context, *v1.ListOrdersRequest) (*v1.ListOrdersResponse, error)
}

const orderReadTimeout = 30 * time.Second

func (r *Registry) ListOrders(ctx context.Context, req *v1.ListOrdersRequest) (*v1.ListOrdersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, orderReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validOrderRequest(req) {
		return unsupportedOrders(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	reader, ok := entry.provider.(OrderReader)
	if !ok || entry.manifest.GetSettingsVersion() != req.GetSettingsVersion() {
		return unsupportedOrders(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ListOrders", req, reader.ListOrders)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ListOrders(ctx context.Context, req *v1.ListOrdersRequest) (*v1.ListOrdersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, orderReadTimeout)
	defer cancel()
	if !validOrderRequest(req) {
		return unsupportedOrders(), nil
	}
	result, err := r.client.ListOrders(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) ListOrders(ctx context.Context, req *v1.ListOrdersRequest) (*v1.ListOrdersResponse, error) {
	reader, ok := s.executor.(OrderReader)
	if !ok {
		return unsupportedOrders(), nil
	}
	result, err := reader.ListOrders(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validOrderRequest(req *v1.ListOrdersRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccount() == "" ||
		req.GetAccessToken() == "" || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedOrders() *v1.ListOrdersResponse {
	return &v1.ListOrdersResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
