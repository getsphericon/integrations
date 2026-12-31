package telegram

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/mymmrac/telego"
)

// CheckConnection verifies that the configured token belongs to its bot.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetAccount().GetProviderId() != ID || req.GetAccount().GetSettingsVersion() != 1 {
		return &v1.CheckConnectionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token := req.GetAccount().GetCredentials().GetValues()["token"]
	bot, ok := a.accountBot(token)
	if !ok {
		return invalidCredentials(), nil
	}
	me, err := bot.GetMe(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		out := failure(err)
		if out.GetErrorCode() == 401 || out.GetErrorCode() == 403 {
			return invalidCredentials(), nil
		}
		if out.GetErrorCode() == http.StatusTooManyRequests {
			return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{
				Kind: v1.IssueKind_ISSUE_KIND_THROTTLED, ErrorCode: out.GetErrorCode(), RetryAfter: out.GetRetryAfter(),
			}}, nil
		}
	}
	if err != nil || me == nil || me.ID <= 0 || me.Username == "" {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		}, nil
	}
	id := strconv.FormatInt(me.ID, 10)
	tokenID, _, _ := strings.Cut(token, ":")
	if id != tokenID {
		return invalidCredentials(), nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		Features: []*v1.FeatureCheck{{
			Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
			HookState:   checkWebhook(ctx, bot, req.GetExpectedHookUrl()),
			UseSettings: map[string]string{"username": me.Username},
		}},
	}, nil
}

func invalidCredentials() *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	}
}

// A failed webhook read does not revoke the access getMe just confirmed.
func checkWebhook(ctx context.Context, bot *telego.Bot, expected string) v1.HookState {
	if expected == "" {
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
