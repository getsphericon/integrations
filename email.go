package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// MaxEmailMIMEBytes leaves room for the envelope and credentials within gRPC's
// default 4 MiB receive limit. The same bound applies to embedded execution.
const MaxEmailMIMEBytes = 3 << 20

const maxEmailRequestBytes = 4 << 20

// EmailExecutor delivers a caller-built MIME message. An execution error leaves
// acceptance unknown. Callers must not replay such a request.
type EmailExecutor interface {
	SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error)
}

func refuseEmail(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendEmailResponse {
	return &v1.SendEmailResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func checkEmail(req *v1.SendEmailRequest) *v1.SendEmailResponse {
	if len(req.GetMime()) > MaxEmailMIMEBytes || proto.Size(req) > maxEmailRequestBytes {
		return refuseEmail(v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 ||
		len(req.GetMime()) == 0 || req.GetEnvelopeFrom() == "" || len(req.GetEnvelopeTo()) == 0 {
		return refuseEmail(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	// Protobuf requires UTF-8 for strings but leaves MIME bytes unchanged.
	if _, err := proto.Marshal(req); err != nil {
		return refuseEmail(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	return nil
}

func (r *Registry) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkEmail(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	sender, ok := entry.provider.(EmailExecutor)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return refuseEmail(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "SendEmail", req, sender.SendEmail)
	return result, safeOperationError(err)
}

func (r *remote) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkEmail(req); refusal != nil {
		return refusal, nil
	}
	result, err := r.client.SendEmail(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	if refusal := checkEmail(req); refusal != nil {
		return refusal, nil
	}
	sender, ok := s.executor.(EmailExecutor)
	if !ok {
		return refuseEmail(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := sender.SendEmail(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
