package integrations

import (
	"context"
	"net/url"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// OrderSubscriber manages the paid order subscription for one store and callback URL.
type OrderSubscriber interface {
	SetOrderSubscription(context.Context, *v1.OrderSubscriptionRequest) (*v1.OrderSubscriptionResponse, error)
}

const subscriptionTimeout = 15 * time.Second

func (r *Registry) SetOrderSubscription(ctx context.Context, req *v1.OrderSubscriptionRequest) (*v1.OrderSubscriptionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validSubscription(req) {
		return unsupportedSubscription(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	subscriber, ok := entry.provider.(OrderSubscriber)
	if !ok || req.GetSettingsVersion() != entry.manifest.GetSettingsVersion() {
		return unsupportedSubscription(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "SetOrderSubscription", req, subscriber.SetOrderSubscription)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) SetOrderSubscription(ctx context.Context, req *v1.OrderSubscriptionRequest) (*v1.OrderSubscriptionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validSubscription(req) {
		return unsupportedSubscription(), nil
	}
	response, err := r.client.SetOrderSubscription(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) SetOrderSubscription(ctx context.Context, req *v1.OrderSubscriptionRequest) (*v1.OrderSubscriptionResponse, error) {
	subscriber, ok := s.executor.(OrderSubscriber)
	if !ok {
		return unsupportedSubscription(), nil
	}
	response, err := subscriber.SetOrderSubscription(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validSubscription(req *v1.OrderSubscriptionRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccount() == "" ||
		req.GetAccessToken() == "" || proto.Size(req) > 32<<10 {
		return false
	}
	target, err := url.Parse(req.GetUrl())
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return false
	}
	_, err = proto.Marshal(req)
	return err == nil
}

func unsupportedSubscription() *v1.OrderSubscriptionResponse {
	return &v1.OrderSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
