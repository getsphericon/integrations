package telegram

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/mymmrac/telego"
)

// ConfigureHook registers the callback or releases it while it points at the expected URL.
func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	bot, ok := a.accountBot(req.GetCredentials()["token"])
	if !ok {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, ErrorCode: 401}, nil
	}
	if req.GetUrl() == "" {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, ErrorCode: 400}, nil
	}
	hook, err := bot.GetWebhookInfo(ctx)
	if err != nil {
		return hookFailure(ctx, err)
	}
	if hook == nil {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}, nil
	}
	switch req.GetAction() {
	case v1.HookAction_HOOK_ACTION_REGISTER:
		if hook.URL == req.GetUrl() {
			return &v1.ConfigureHookResponse{Registered: true}, nil
		}
		if hook.URL != "" && hook.URL != req.GetPreviousUrl() {
			return &v1.ConfigureHookResponse{HeldElsewhere: true}, nil
		}
		err := bot.SetWebhook(ctx, &telego.SetWebhookParams{
			URL: req.GetUrl(), SecretToken: req.GetSecret(),
			AllowedUpdates:     []string{"message", "callback_query", "my_chat_member"},
			DropPendingUpdates: req.GetDiscardPending(),
		})
		if err != nil {
			return hookFailure(ctx, err)
		}
		return &v1.ConfigureHookResponse{Registered: true}, nil
	case v1.HookAction_HOOK_ACTION_RELEASE:
		if hook.URL != req.GetUrl() {
			return &v1.ConfigureHookResponse{HeldElsewhere: hook.URL != ""}, nil
		}
		if err := bot.DeleteWebhook(ctx, &telego.DeleteWebhookParams{}); err != nil {
			return hookFailure(ctx, err)
		}
		return &v1.ConfigureHookResponse{}, nil
	default:
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
}

func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.InspectHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	bot, ok := a.accountBot(req.GetCredentials()["token"])
	if !ok {
		return &v1.InspectHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, ErrorCode: 401}, nil
	}
	hook, err := bot.GetWebhookInfo(ctx)
	if err != nil {
		result, err := hookFailure(ctx, err)
		return &v1.InspectHookResponse{Issue: result.GetIssue(), ErrorCode: result.GetErrorCode()}, err
	}
	if hook == nil {
		return &v1.InspectHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}, nil
	}
	return &v1.InspectHookResponse{Url: hook.URL}, nil
}

func hookFailure(ctx context.Context, err error) (*v1.ConfigureHookResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := failure(err)
	issue := v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	switch {
	case out.code == 401 || out.code == 403:
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case out.outcome == v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED || out.diagnostic == v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED:
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	return &v1.ConfigureHookResponse{Issue: issue, ErrorCode: out.code}, nil
}
