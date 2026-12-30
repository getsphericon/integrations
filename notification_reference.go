package integrations

import (
	"context"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// NotificationResolver reads the verified reference with the Connection account access.
type NotificationResolver interface {
	ResolveNotification(context.Context, *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error)
}

var resolveNotification = operation[NotificationResolver, *v1.ResolveNotificationRequest, *v1.ResolveNotificationResponse]{
	name: "ResolveNotification", timeout: importReadTimeout,
	of:     func(p Provider) NotificationResolver { return p.Notifications },
	method: NotificationResolver.ResolveNotification, rpc: v1.ExecutorV6ServiceClient.ResolveNotification,
	declared: func(manifest *v1.ProviderManifest) bool {
		return manifest.GetDataSource().GetReceiveEvents().GetNotificationReferences()
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Issue: issue}
	}),
	check: invalidUnless(func(req *v1.ResolveNotificationRequest) bool {
		return ofOneAccount(req) && ValidNotificationReference(req.GetReference())
	}),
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

// MaxNotificationReferences bounds the occurrences one delivery can name.
const MaxNotificationReferences = 1000

// MaxNotificationFactsBytes bounds what a reference keeps of its callback.
const MaxNotificationFactsBytes = 16 << 10

// ValidNotificationReference checks the bounded reference before storing or resolving it.
func ValidNotificationReference(ref *v1.NotificationReference) bool {
	return ref.GetKind() != "" && len(ref.GetKind()) <= 128 &&
		ref.GetId() != "" && len(ref.GetId()) <= 512 && len(ref.GetFacts()) <= MaxNotificationFactsBytes &&
		strings.TrimSpace(ref.GetDeliveryId()) != "" && len(ref.GetDeliveryId()) <= 512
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
	if len(items) == 0 || len(items) > MaxEventSourceOperations || proto.Size(result) > maxCallbackBodyBytes || !validFacts(items...) {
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
