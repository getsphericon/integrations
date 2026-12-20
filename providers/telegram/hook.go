package telegram

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ConfigureHook points the bot's webhook at the caller's URL, or removes it while it still points
// there. The webhook's secret token is what Telegram sends back in SecretHeader.
func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	if req.GetProviderId() != ID || req.GetSettingsVersion() != 1 {
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	call := &v1.TelegramRequest{ProviderId: ID, Credentials: req.GetCredentials()}
	switch req.GetAction() {
	case v1.HookAction_HOOK_ACTION_REGISTER:
		call.Operation = &v1.TelegramRequest_Register{Register: &v1.TelegramWebhook{
			Url: req.GetUrl(), SecretToken: req.GetSecret(), DropPendingUpdates: req.GetDiscardPending(),
		}}
	case v1.HookAction_HOOK_ACTION_RELEASE:
		call.Operation = &v1.TelegramRequest_Release{Release: &v1.TelegramRelease{ExpectedUrl: req.GetUrl()}}
	default:
		return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	reply, err := a.Telegram(ctx, call)
	if err != nil {
		return nil, err
	}
	out := &v1.ConfigureHookResponse{ErrorCode: reply.GetErrorCode()}
	switch {
	case reply.GetOutcome() == v1.SendOutcome_SEND_OUTCOME_ACCEPTED:
		out.Registered = req.GetAction() == v1.HookAction_HOOK_ACTION_REGISTER
	case reply.GetErrorCode() == 401 || reply.GetErrorCode() == 403 || reply.GetDiagnostic() == v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN:
		out.Issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case reply.GetOutcome() == v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, reply.GetDiagnostic() == v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED:
		out.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	default:
		// The bot refused the URL (a webhook Telegram does not accept): the code says which refusal.
		out.Issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	return out, nil
}
