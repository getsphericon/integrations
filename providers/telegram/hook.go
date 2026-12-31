package telegram

import (
	"context"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/hookownership"
	"github.com/mymmrac/telego"
)

// ConfigureHook registers the callback or releases it while it points at the expected URL.
func (a *Adapter) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	if req.GetAccount().GetProviderId() != ID || req.GetAccount().GetSettingsVersion() != 1 {
		return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	bot, ok := a.accountBot(req.GetAccount().GetCredentials().GetValues()["token"])
	if !ok {
		return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: 401}}, nil
	}
	if req.GetUrl() == "" {
		return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, ErrorCode: 400}}, nil
	}
	hook, err := bot.GetWebhookInfo(ctx)
	if err != nil {
		return hookFailure(ctx, err)
	}
	if hook == nil {
		return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}, nil
	}
	if result := hookownership.WithoutWrite(req, hook.URL, false); result != nil {
		return result, nil
	}
	if req.GetAction() == v1.HookAction_HOOK_ACTION_RELEASE {
		if err := bot.DeleteWebhook(ctx, &telego.DeleteWebhookParams{}); err != nil {
			return hookFailure(ctx, err)
		}
		return &v1.ConfigureHookResponse{}, nil
	}
	if err := bot.SetWebhook(ctx, &telego.SetWebhookParams{
		URL: req.GetUrl(), SecretToken: req.GetSecret(),
		AllowedUpdates:     []string{"message", "callback_query", "my_chat_member"},
		DropPendingUpdates: req.GetDiscardPending(),
	}); err != nil {
		return hookFailure(ctx, err)
	}
	return &v1.ConfigureHookResponse{Registered: true}, nil
}

func (a *Adapter) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	if req.GetAccount().GetProviderId() != ID || req.GetAccount().GetSettingsVersion() != 1 {
		return &v1.InspectHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	bot, ok := a.accountBot(req.GetAccount().GetCredentials().GetValues()["token"])
	if !ok {
		return &v1.InspectHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: 401}}, nil
	}
	hook, err := bot.GetWebhookInfo(ctx)
	if err != nil {
		result, err := hookFailure(ctx, err)
		return &v1.InspectHookResponse{Issue: result.GetIssue()}, err
	}
	if hook == nil {
		return &v1.InspectHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}, nil
	}
	return &v1.InspectHookResponse{Url: hook.URL}, nil
}

func hookFailure(ctx context.Context, err error) (*v1.ConfigureHookResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := failure(err)
	issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, ErrorCode: out.GetErrorCode(), RetryAfter: out.GetRetryAfter()}
	switch {
	case out.GetErrorCode() == 401 || out.GetErrorCode() == 403:
		issue.Kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	case out.GetErrorCode() == http.StatusTooManyRequests:
		issue.Kind = v1.IssueKind_ISSUE_KIND_THROTTLED
	case out.GetOutcome() == v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED || out.GetDiagnostic() == v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED:
		issue.Kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	}
	return &v1.ConfigureHookResponse{Issue: issue}, nil
}
