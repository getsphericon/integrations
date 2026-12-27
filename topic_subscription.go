package integrations

import (
	"context"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const subscriptionTimeout = 15 * time.Second

// TopicSubscriber reconciles a declared topic at the exact receiving address.
type TopicSubscriber interface {
	SetTopicSubscription(context.Context, *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error)
}

var setTopicSubscription = operation[TopicSubscriber, *v1.TopicSubscriptionRequest, *v1.TopicSubscriptionResponse]{
	name: "TopicSubscription", timeout: subscriptionTimeout,
	of:     func(p Provider) TopicSubscriber { return p.Topics },
	method: TopicSubscriber.SetTopicSubscription, rpc: v1.ExecutorV6ServiceClient.TopicSubscription,
	declared: func(manifest *v1.ProviderManifest) bool {
		return len(manifest.GetDataSource().GetSubscriptionTopics()) != 0
	},
	accepts: func(manifest *v1.ProviderManifest, req *v1.TopicSubscriptionRequest) bool {
		return slices.ContainsFunc(manifest.GetDataSource().GetSubscriptionTopics(), func(topic *v1.SubscriptionTopic) bool {
			return topic.GetId() == req.GetTopicId()
		})
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.TopicSubscriptionResponse {
		return &v1.TopicSubscriptionResponse{Issue: issue}
	}),
	check: invalidUnless(func(req *v1.TopicSubscriptionRequest) bool {
		target, err := url.Parse(req.GetUrl())
		return req.GetAccountId() != "" && sourceResourceID.MatchString(req.GetTopicId()) &&
			err == nil && target.Scheme == "https" && target.Hostname() != "" && target.User == nil && target.Fragment == ""
	}),
}

func (r *Registry) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	return setTopicSubscription.run(ctx, r, req)
}

func (r *remote) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	return setTopicSubscription.call(ctx, r, req)
}

func (s *server) TopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	return setTopicSubscription.serve(ctx, s.executor, req)
}
