package integrations

import (
	"context"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	subscriptionTimeout = 15 * time.Second
	// A subscription carries every set of parameters asked for since the last success. Past the bound it
	// could be neither changed nor removed, so this one is wider than other requests'.
	maxSubscriptionRequestBytes = 256 << 10
)

// TopicSubscriber reconciles a declared topic at the exact receiving address.
type TopicSubscriber interface {
	SetTopicSubscription(context.Context, *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error)
}

func (r *Registry) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validTopicSubscription(req) {
		return unsupportedTopicSubscription(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	subscriber, ok := entry.provider.(TopicSubscriber)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) ||
		!slices.ContainsFunc(entry.manifest.GetDataSource().GetSubscriptionTopics(), func(topic *v1.SubscriptionTopic) bool {
			return topic.GetId() == req.GetTopicId()
		}) {
		return unsupportedTopicSubscription(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "TopicSubscription", req, subscriber.SetTopicSubscription)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, subscriptionTimeout)
	defer cancel()
	if !validTopicSubscription(req) {
		return unsupportedTopicSubscription(), nil
	}
	response, err := r.client.TopicSubscription(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) TopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	subscriber, ok := s.executor.(TopicSubscriber)
	if !ok {
		return unsupportedTopicSubscription(), nil
	}
	response, err := subscriber.SetTopicSubscription(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validTopicSubscription(req *v1.TopicSubscriptionRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccountId() == "" ||
		!sourceResourceID.MatchString(req.GetTopicId()) || proto.Size(req) > maxSubscriptionRequestBytes {
		return false
	}
	target, err := url.Parse(req.GetUrl())
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return false
	}
	_, err = proto.Marshal(req)
	return err == nil
}

func unsupportedTopicSubscription() *v1.TopicSubscriptionResponse {
	return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
