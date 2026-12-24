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

func (r *Registry) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, importReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validNotificationRequest(req) {
		return nil, errExecutorOperation
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	reader, ok := entry.provider.(NotificationResolver)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return nil, errExecutorOperation
	}
	if !entry.manifest.GetDataSource().GetReceiveEvents().GetNotificationReferences() {
		return nil, errExecutorOperation
	}
	result, err := observeProviderCall(ctx, r, entry, "ResolveNotification", req, reader.ResolveNotification)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if !validNotificationResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, importReadTimeout)
	defer cancel()
	if !validNotificationRequest(req) {
		return nil, errExecutorOperation
	}
	result, err := r.client.ResolveNotification(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	if !validNotificationResult(result) {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (s *server) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reader, ok := s.executor.(NotificationResolver)
	if !ok {
		return nil, serverError(errExecutorOperation)
	}
	result, err := reader.ResolveNotification(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

// MaxNotificationReferences bounds the occurrences one delivery can name.
const MaxNotificationReferences = 1000

// MaxNotificationFactsBytes bounds what a reference keeps of its callback.
const MaxNotificationFactsBytes = 16 << 10

// A resolve request holds a reference with its facts and, beside it, the account's settings.
const maxNotificationRequestBytes = MaxNotificationFactsBytes + 32<<10

// ValidNotificationReference checks the bounded reference before storing or resolving it.
func ValidNotificationReference(ref *v1.NotificationReference) bool {
	return ref.GetKind() != "" && len(ref.GetKind()) <= 128 &&
		ref.GetId() != "" && len(ref.GetId()) <= 512 && len(ref.GetFacts()) <= MaxNotificationFactsBytes &&
		strings.TrimSpace(ref.GetDeliveryId()) != "" && len(ref.GetDeliveryId()) <= 512
}

func validNotificationRequest(req *v1.ResolveNotificationRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetAccountId() == "" ||
		!ValidNotificationReference(req.GetReference()) || proto.Size(req) > maxNotificationRequestBytes ||
		(req.GetOauth() != nil && (req.GetOauth().GetAccount() != req.GetAccountId() ||
			len(req.GetCredentials()) != 0)) {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func validNotificationResult(result *v1.ResolveNotificationResponse) bool {
	if result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return result.GetResult() == nil
	}
	switch result.GetIgnored() {
	case v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED:
		return true
	}
	items := result.GetOperations().GetItems()
	if len(items) == 0 || len(items) > MaxEventSourceOperations || proto.Size(result) > maxCallbackBodyBytes || !validOrders(items) {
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
