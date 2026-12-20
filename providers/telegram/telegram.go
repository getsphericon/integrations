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
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_HOOK_SETUP},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT},
		SendersPerAccount:    v1.SendersPerAccount_SENDERS_PER_ACCOUNT_ONE,
		AccountNoun:          "bot", AccountNounPlural: "bots",
		// Telegram's bulk limit of a bot: about 30 messages a second.
		SendPerSecond: 30,
		UseSchemasJson: map[string]string{
			v1.Capability_CAPABILITY_TELEGRAM_BOT.String(): `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["username"],"x-identity":["username"],"properties":{"username":{"type":"string","title":"Bot username","description":"The username BotFather gave the bot, without the @. People start the bot at t.me/<username>.","pattern":"^[A-Za-z][A-Za-z0-9_]{4,31}$"}}}`,
		},
		InboundAdapters: []*v1.InboundAdapter{{
			Name: "telegram", SigningScheme: "secret-token",
			SecretSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["secret"],"properties":{"secret":{"type":"string","title":"Webhook secret token","writeOnly":true}}}`,
		}},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["token"],"x-identity":["token"],"properties":{"token":{"type":"string","title":"Bot token","x-identity-until":":","description":"Send /newbot to @BotFather in Telegram and copy the whole token from its reply, including the digits before the colon.","writeOnly":true,"pattern":"^[0-9]+:[A-Za-z0-9_-]{35}$"}}}`,
	}
}

func (a *Adapter) bot(token string) (*telego.Bot, error) {
	return telego.NewBot(token, telego.WithAPIServer(a.apiURL), telego.WithHTTPClient(a.client), telego.WithDiscardLogger())
}

func (a *Adapter) Telegram(ctx context.Context, req *v1.TelegramRequest) (*v1.TelegramResponse, error) {
	token := req.GetCredentials()["token"]
	if !ValidToken(token) {
		return refused(401, v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN), nil
	}
	bot, err := a.bot(token)
	if err != nil {
		return refused(401, v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN), nil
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
			return refused(400, v1.Diagnostic_DIAGNOSTIC_INVALID_WEBHOOK), nil
		}
		err = bot.SetWebhook(ctx, &telego.SetWebhookParams{
			URL: hook.GetUrl(), SecretToken: hook.GetSecretToken(),
			AllowedUpdates:     []string{"message", "callback_query", "my_chat_member"},
			DropPendingUpdates: hook.GetDropPendingUpdates(),
		})
	case *v1.TelegramRequest_Release:
		if op.Release.GetExpectedUrl() == "" {
			return refused(400, v1.Diagnostic_DIAGNOSTIC_INVALID_WEBHOOK), nil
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
		return refused(400, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST), nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failure(err), nil
	}
	return out, nil
}

func refused(code int32, diagnostic v1.Diagnostic) *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, ErrorCode: code, Diagnostic: diagnostic}
}

func unconfirmed() *v1.TelegramResponse {
	return &v1.TelegramResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN}
}

func failure(err error) *v1.TelegramResponse {
	var operation *net.OpError
	if errors.As(err, &operation) && operation.Op == "dial" {
		return refused(0, v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED)
	}
	var api *telegoapi.Error
	if !errors.As(err, &api) || api.ErrorCode < 400 || api.ErrorCode >= 500 {
		return unconfirmed()
	}
	description := strings.ToLower(api.Description)
	diagnostic := v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	switch {
	case api.ErrorCode == 403 && strings.Contains(description, "bot was blocked by the user"):
		diagnostic = v1.Diagnostic_DIAGNOSTIC_BOT_BLOCKED
	case strings.Contains(description, "chat not found"):
		diagnostic = v1.Diagnostic_DIAGNOSTIC_CHAT_NOT_FOUND
	case strings.Contains(description, "user is deactivated"):
		diagnostic = v1.Diagnostic_DIAGNOSTIC_USER_DEACTIVATED
	case strings.Contains(description, "bad webhook"):
		diagnostic = v1.Diagnostic_DIAGNOSTIC_BAD_WEBHOOK
	case strings.Contains(description, "can't parse entities"):
		diagnostic = v1.Diagnostic_DIAGNOSTIC_CANNOT_PARSE_ENTITIES
	}
	out := refused(int32(api.ErrorCode), diagnostic)
	if api.Parameters != nil && api.Parameters.RetryAfter > 0 && api.Parameters.RetryAfter <= 1<<31-1 {
		out.RetryAfterSeconds = int32(api.Parameters.RetryAfter)
	}
	return out
}
