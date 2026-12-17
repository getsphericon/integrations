// Package telegram implements stateless Telegram Bot API operations.
package telegram

import (
	"context"
	_ "embed"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
)

//go:embed telegram.png
var telegramLogo string

const (
	ID            = "telegram"
	DefaultAPIURL = "https://api.telegram.org"
)

var tokenFormat = regexp.MustCompile(`^\d+:[\w-]{35}$`)

func ValidToken(token string) bool { return tokenFormat.MatchString(token) }

type Adapter struct {
	client *http.Client
	apiURL string
}

func New(client *http.Client, apiURL string) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	config := *client
	config.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: &config, apiURL: strings.TrimRight(apiURL, "/")}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(telegramLogo),
		ProviderId: ID, DisplayName: "Telegram", SettingsVersion: 1,
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/telegram",
		Description:          "Send messages and receive replies with your Telegram bot.",
		Maturity:             v1.Maturity_MATURITY_STABLE,
		Categories:           []v1.Category{v1.Category_CATEGORY_MESSAGING, v1.Category_CATEGORY_CHAT},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT},
		AccountSchemaJson:    `{"type":"object","required":["token"],"properties":{"token":{"type":"string","title":"Bot token","description":"Send /newbot to @BotFather in Telegram and copy the whole token from its reply, including the digits before the colon.","writeOnly":true,"pattern":"^[0-9]+:[A-Za-z0-9_-]{35}$"}}}`,
	}
}

func (a *Adapter) Telegram(ctx context.Context, req *v1.TelegramRequest) (*v1.TelegramResponse, error) {
	if !ValidToken(req.GetToken()) {
		return refused(401, "invalid_token"), nil
	}
	bot, err := telego.NewBot(req.GetToken(), telego.WithAPIServer(a.apiURL), telego.WithHTTPClient(a.client), telego.WithDiscardLogger())
	if err != nil {
		return refused(401, "invalid_token"), nil
	}
	out := &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}
	switch op := req.GetOperation().(type) {
	case *v1.TelegramRequest_Identify:
		var me *telego.BotFullInfo
		me, err = bot.GetMe(ctx)
		if err == nil {
			if me == nil || me.ID <= 0 || me.Username == "" {
				return unconfirmed(), nil
			}
			out.BotId, out.Username = me.ID, me.Username
		}
	case *v1.TelegramRequest_Register:
		hook := op.Register
		if hook.GetUrl() == "" {
			return refused(400, "invalid_webhook"), nil
		}
		err = bot.SetWebhook(ctx, &telego.SetWebhookParams{
			URL: hook.GetUrl(), SecretToken: hook.GetSecretToken(),
			AllowedUpdates:     []string{"message", "callback_query", "my_chat_member"},
			DropPendingUpdates: hook.GetDropPendingUpdates(),
		})
	case *v1.TelegramRequest_Release:
		if op.Release.GetExpectedUrl() == "" {
			return refused(400, "invalid_webhook"), nil
		}
		var hook *telego.WebhookInfo
		hook, err = bot.GetWebhookInfo(ctx)
		if err == nil {
			if hook == nil {
				return unconfirmed(), nil
			}
			if hook.URL == op.Release.GetExpectedUrl() {
				err = bot.DeleteWebhook(ctx, &telego.DeleteWebhookParams{})
			}
		}
	case *v1.TelegramRequest_Send:
		return send(ctx, bot, op.Send), nil
	case *v1.TelegramRequest_Acknowledge:
		err = bot.AnswerCallbackQuery(ctx, &telego.AnswerCallbackQueryParams{CallbackQueryID: op.Acknowledge.GetCallbackId()})
	default:
		return refused(400, "invalid_request"), nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failure(err), nil
	}
	return out, nil
}

func refused(code int32, reason string) *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, ErrorCode: code, Reason: reason}
}

func unconfirmed() *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Reason: "unconfirmed"}
}

func failure(err error) *v1.TelegramResponse {
	var operation *net.OpError
	if errors.As(err, &operation) && operation.Op == "dial" {
		return refused(0, "not_connected")
	}
	var api *telegoapi.Error
	if !errors.As(err, &api) || api.ErrorCode < 400 || api.ErrorCode >= 500 {
		return unconfirmed()
	}
	description := strings.ToLower(api.Description)
	reason := "provider_refused"
	switch {
	case api.ErrorCode == 403 && strings.Contains(description, "bot was blocked by the user"):
		reason = "bot was blocked by the user"
	case strings.Contains(description, "chat not found"):
		reason = "chat not found"
	case strings.Contains(description, "user is deactivated"):
		reason = "user is deactivated"
	case strings.Contains(description, "bad webhook"):
		reason = "bad webhook"
	case strings.Contains(description, "can't parse entities"):
		reason = "can't parse entities"
	}
	out := refused(int32(api.ErrorCode), reason)
	if api.Parameters != nil && api.Parameters.RetryAfter > 0 && api.Parameters.RetryAfter <= 1<<31-1 {
		out.RetryAfterSeconds = int32(api.Parameters.RetryAfter)
	}
	return out
}
