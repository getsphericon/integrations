package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// TelegramExecutor performs stateless bot operations.
type TelegramExecutor interface {
	Telegram(context.Context, *v1.TelegramRequest) (*v1.TelegramResponse, error)
}

func telegramUnsupported() *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER}
}

func validTelegramRequest(req *v1.TelegramRequest) bool {
	// Embedded and remote callers get the same refusal for non-UTF-8 strings.
	if req == nil || req.GetOperation() == nil {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func invalidTelegram() *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST}
}

func (r *Registry) Telegram(ctx context.Context, req *v1.TelegramRequest) (*v1.TelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validTelegramRequest(req) {
		return invalidTelegram(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	executor, ok := entry.provider.(TelegramExecutor)
	if !ok {
		return telegramUnsupported(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "Telegram", req, executor.Telegram)
	return result, safeOperationError(err)
}

func (r *remote) Telegram(ctx context.Context, req *v1.TelegramRequest) (*v1.TelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validTelegramRequest(req) {
		return invalidTelegram(), nil
	}
	result, err := r.client.Telegram(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) Telegram(ctx context.Context, req *v1.TelegramRequest) (*v1.TelegramResponse, error) {
	executor, ok := s.executor.(TelegramExecutor)
	if !ok {
		return telegramUnsupported(), nil
	}
	result, err := executor.Telegram(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
