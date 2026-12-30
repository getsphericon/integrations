package executor

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

var resolveNotification = operation[integrations.NotificationResolver, *v1.ResolveNotificationRequest, *v1.ResolveNotificationResponse]{
	name: "ResolveNotification", timeout: integrations.ReadTimeout,
	to:     knownAccount,
	of:     func(p integrations.Provider) integrations.NotificationResolver { return p.Notifications },
	method: integrations.NotificationResolver.ResolveNotification, rpc: v1.ExecutorV6ServiceClient.ResolveNotification,
	declared: func(manifest *v1.ProviderManifest) bool {
		return manifest.GetDataSource().GetReceiveEvents().GetNotificationReferences()
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Issue: issue}
	}),
	check: invalidUnless(func(req *v1.ResolveNotificationRequest) bool {
		return integrations.ValidNotificationReference(req.GetReference())
	}),
	events: func(result *v1.ResolveNotificationResponse) []*v1.EventSourceResult {
		return result.GetOperations().GetItems()
	},
	sound: validNotificationResult,
}

func (r *Registry) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	return resolveNotification.run(ctx, r, req)
}

func (r *remote) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	return resolveNotification.call(ctx, r, req)
}

func (s *server) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	return resolveNotification.serve(ctx, s.executor, req)
}

func validNotificationResult(result *v1.ResolveNotificationResponse) bool {
	if result.GetIssue() != nil {
		return result.GetResult() == nil
	}
	switch result.GetIgnored() {
	case v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED:
		return true
	}
	items := result.GetOperations().GetItems()
	if len(items) == 0 || len(items) > integrations.MaxEventSourceOperations || proto.Size(result) > maxCallbackBodyBytes || !validFacts(items...) {
		return false
	}
	for _, item := range items {
		if item.GetOperation() == nil ||
			(item.GetTrack() != nil && item.GetOccurredAt().CheckValid() != nil) ||
			(item.GetPropertiesAsOf() != nil && item.GetPropertiesAsOf().CheckValid() != nil) {
			return false
		}
	}
	_, err := proto.Marshal(result)
	return err == nil
}
