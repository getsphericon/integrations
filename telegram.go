package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// TelegramExecutor sends messages and acknowledges incoming button queries for the Telegram Channel.
type TelegramExecutor interface {
	SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error)
	AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error)
}

func checkSendTelegram(req *v1.SendTelegramRequest) *v1.SendTelegramResponse {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetChatId() == "" {
		return &v1.SendTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST}
	}
	if _, err := proto.Marshal(req); err != nil {
		return &v1.SendTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8}
	}
	return nil
}

func (r *Registry) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkSendTelegram(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	executor, ok := entry.provider.(TelegramExecutor)
	if !ok || entry.manifest.GetSettingsVersion() != req.GetSettingsVersion() {
		return &v1.SendTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER}, nil
	}
	result, err := observeProviderCall(ctx, r, entry, "SendTelegram", req, executor.SendTelegram)
	return result, safeOperationError(err)
}

func (r *remote) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkSendTelegram(req); refusal != nil {
		return refusal, nil
	}
	result, err := r.client.SendTelegram(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	if refusal := checkSendTelegram(req); refusal != nil {
		return refusal, nil
	}
	executor, ok := s.executor.(TelegramExecutor)
	if !ok {
		return &v1.SendTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER}, nil
	}
	result, err := executor.SendTelegram(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func checkAcknowledgeTelegram(req *v1.AcknowledgeTelegramRequest) *v1.AcknowledgeTelegramResponse {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || req.GetCallbackId() == "" {
		return &v1.AcknowledgeTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST}
	}
	if _, err := proto.Marshal(req); err != nil {
		return &v1.AcknowledgeTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8}
	}
	return nil
}

func (r *Registry) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkAcknowledgeTelegram(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	executor, ok := entry.provider.(TelegramExecutor)
	if !ok || entry.manifest.GetSettingsVersion() != req.GetSettingsVersion() {
		return &v1.AcknowledgeTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER}, nil
	}
	result, err := observeProviderCall(ctx, r, entry, "AcknowledgeTelegram", req, executor.AcknowledgeTelegram)
	return result, safeOperationError(err)
}

func (r *remote) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkAcknowledgeTelegram(req); refusal != nil {
		return refusal, nil
	}
	result, err := r.client.AcknowledgeTelegram(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	if refusal := checkAcknowledgeTelegram(req); refusal != nil {
		return refusal, nil
	}
	executor, ok := s.executor.(TelegramExecutor)
	if !ok {
		return &v1.AcknowledgeTelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER}, nil
	}
	result, err := executor.AcknowledgeTelegram(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
