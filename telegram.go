package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// TelegramExecutor sends messages and acknowledges incoming button queries for the Telegram Channel.
type TelegramExecutor interface {
	SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error)
	AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error)
}

var sendTelegram = operation[TelegramExecutor, *v1.SendTelegramRequest, *v1.SendTelegramResponse]{
	name: "SendTelegram", timeout: sendTimeout,
	of:     func(p Provider) TelegramExecutor { return p.Telegram },
	method: TelegramExecutor.SendTelegram, rpc: v1.ExecutorV6ServiceClient.SendTelegram,
	declared: withCapability(v1.Capability_CAPABILITY_TELEGRAM_BOT),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, _ v1.FailureKind) *v1.SendTelegramResponse {
		return &v1.SendTelegramResponse{Outcome: outcome, Diagnostic: diagnostic}
	}),
	check: invalidUnless(func(req *v1.SendTelegramRequest) bool { return req.GetChatId() != "" }),
}

func (r *Registry) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	return sendTelegram.run(ctx, r, req)
}

func (r *remote) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	return sendTelegram.call(ctx, r, req)
}

func (s *server) SendTelegram(ctx context.Context, req *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	return sendTelegram.serve(ctx, s.executor, req)
}

var acknowledgeTelegram = operation[TelegramExecutor, *v1.AcknowledgeTelegramRequest, *v1.AcknowledgeTelegramResponse]{
	name: "AcknowledgeTelegram", timeout: sendTimeout,
	of:     func(p Provider) TelegramExecutor { return p.Telegram },
	method: TelegramExecutor.AcknowledgeTelegram, rpc: v1.ExecutorV6ServiceClient.AcknowledgeTelegram,
	declared: withCapability(v1.Capability_CAPABILITY_TELEGRAM_BOT),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, _ v1.FailureKind) *v1.AcknowledgeTelegramResponse {
		return &v1.AcknowledgeTelegramResponse{Outcome: outcome, Diagnostic: diagnostic}
	}),
	check: invalidUnless(func(req *v1.AcknowledgeTelegramRequest) bool { return req.GetCallbackId() != "" }),
}

func (r *Registry) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	return acknowledgeTelegram.run(ctx, r, req)
}

func (r *remote) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	return acknowledgeTelegram.call(ctx, r, req)
}

func (s *server) AcknowledgeTelegram(ctx context.Context, req *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	return acknowledgeTelegram.serve(ctx, s.executor, req)
}
