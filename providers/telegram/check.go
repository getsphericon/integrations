package telegram

import (
	"context"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CheckConnection verifies that the configured token belongs to its bot.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.CheckConnectionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	token := req.GetCredentials()["token"]
	botID, _, _ := strings.Cut(token, ":")
	bot, err := a.Telegram(ctx, &v1.TelegramRequest{
		ProviderId: ID, Credentials: req.GetCredentials(), Operation: &v1.TelegramRequest_Identify{Identify: &v1.TelegramIdentify{}},
	})
	if err != nil {
		return nil, err
	}
	if bot.GetErrorCode() == 401 || bot.GetErrorCode() == 403 ||
		(bot.GetOutcome() == v1.SendOutcome_SEND_OUTCOME_ACCEPTED && strconv.FormatInt(bot.GetBotId(), 10) != botID) {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS,
		}, nil
	}
	if bot.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE,
		}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE,
		Features: []*v1.FeatureCheck{{
			Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
			HookState: a.checkWebhook(ctx, token, req.GetExpectedHookUrl()),
		}},
	}, nil
}

// A failed webhook read does not revoke the access getMe just confirmed.
func (a *Adapter) checkWebhook(ctx context.Context, token, expected string) v1.HookState {
	if expected == "" {
		return v1.HookState_HOOK_STATE_UNSPECIFIED
	}
	bot, err := a.bot(token)
	if err != nil {
		return v1.HookState_HOOK_STATE_UNSPECIFIED
	}
	hook, err := bot.GetWebhookInfo(ctx)
	if err != nil || hook == nil {
		return v1.HookState_HOOK_STATE_UNSPECIFIED
	}
	if hook.URL != expected {
		return v1.HookState_HOOK_STATE_SETUP_REQUIRED
	}
	return v1.HookState_HOOK_STATE_VERIFIED
}
