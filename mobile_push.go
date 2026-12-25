package integrations

import (
	"context"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// MobilePushExecutor sends one notification to a person's apps through a push service. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type MobilePushExecutor interface {
	SendMobilePush(context.Context, *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error)
}

func refuseMobilePush(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendMobilePushResponse {
	return &v1.SendMobilePushResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func checkMobilePush(req *v1.SendMobilePushRequest) *v1.SendMobilePushResponse {
	// Protobuf requires UTF-8 for strings. Refuse alike before a provider or the codec sees it.
	if _, err := proto.Marshal(req); err != nil {
		return refuseMobilePush(v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetTo() == "" || req.GetTitle() == "" || req.GetText() == "" ||
		!validPushLink(req.GetLink()) || !validPushImage(req.GetImageUrl()) {
		return refuseMobilePush(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	return nil
}

// validPushLink takes an https address or a deep link of the app's own scheme.
func validPushLink(raw string) bool {
	if raw == "" {
		return true
	}
	link, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch link.Scheme {
	case "https":
		return link.Host != ""
	case "", "http", "javascript", "data", "file":
		return false
	default:
		return true
	}
}

func validPushImage(raw string) bool {
	if raw == "" {
		return true
	}
	image, err := url.Parse(raw)
	return err == nil && image.Scheme == "https" && image.Host != ""
}

func (r *Registry) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkMobilePush(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	sender, ok := entry.provider.(MobilePushExecutor)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return refuseMobilePush(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "SendMobilePush", req, sender.SendMobilePush)
	return result, safeOperationError(err)
}

func (r *remote) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkMobilePush(req); refusal != nil {
		return refusal, nil
	}
	// Commit the RPC when the request is sent so a retry policy cannot replay it.
	result, err := r.client.SendMobilePush(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) SendMobilePush(ctx context.Context, req *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	if refusal := checkMobilePush(req); refusal != nil {
		return refusal, nil
	}
	sender, ok := s.executor.(MobilePushExecutor)
	if !ok {
		return refuseMobilePush(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := sender.SendMobilePush(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
