package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// CustomerReader reads an account-bound page without modifying provider state.
type CustomerReader interface {
	ListCustomers(context.Context, *v1.ListCustomersRequest) (*v1.ListCustomersResponse, error)
}

const customerReadTimeout = 30 * time.Second

func (r *Registry) ListCustomers(ctx context.Context, req *v1.ListCustomersRequest) (*v1.ListCustomersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, customerReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validCustomerRequest(req) {
		return unsupportedCustomers(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	reader, ok := entry.provider.(CustomerReader)
	if !ok || entry.manifest.GetSettingsVersion() != req.GetSettingsVersion() {
		return unsupportedCustomers(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ListCustomers", req, reader.ListCustomers)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ListCustomers(ctx context.Context, req *v1.ListCustomersRequest) (*v1.ListCustomersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, customerReadTimeout)
	defer cancel()
	if !validCustomerRequest(req) {
		return unsupportedCustomers(), nil
	}
	result, err := r.client.ListCustomers(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) ListCustomers(ctx context.Context, req *v1.ListCustomersRequest) (*v1.ListCustomersResponse, error) {
	reader, ok := s.executor.(CustomerReader)
	if !ok {
		return unsupportedCustomers(), nil
	}
	result, err := reader.ListCustomers(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validCustomerRequest(req *v1.ListCustomersRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccount() == "" ||
		req.GetAccessToken() == "" || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedCustomers() *v1.ListCustomersResponse {
	return &v1.ListCustomersResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
