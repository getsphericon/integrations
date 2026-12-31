// Package telegram implements stateless Telegram Bot API operations.
package telegram

import (
	_ "embed"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	"google.golang.org/protobuf/types/known/durationpb"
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

func New(client *http.Client, apiURL string) integrations.Provider {
	if client == nil {
		client = http.DefaultClient
	}
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	config := *client
	config.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	adapter := &Adapter{client: &config, apiURL: strings.TrimRight(apiURL, "/")}
	return integrations.Provider{Manifest: adapter.Manifest(), Telegram: adapter, Callbacks: adapter, Hooks: adapter, Connection: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(telegramLogo),
		ProviderId: ID, DisplayName: "Telegram", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/telegram",
		Description:          "Send messages and receive replies with your Telegram bot.",
		Maturity:             v1.Maturity_MATURITY_STABLE,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryChat()},
		RequestHeaders:       []string{SecretHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_HOOK_SETUP},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT},
		SendersPerAccount:    v1.SendersPerAccount_SENDERS_PER_ACCOUNT_ONE,
		AccountNoun:          "bot", AccountNounPlural: "bots",
		// Telegram's bulk limit of a bot: about 30 messages a second.
		SendPerSecond: 30,
		UseSchemasJson: map[string]string{
			v1.Capability_CAPABILITY_TELEGRAM_BOT.String(): `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["username"],"x-identity":["username"],"properties":{"username":{"type":"string","title":"Bot username","description":"The username BotFather gave the bot. Telegram reports it for the bot token, so it is never typed.","readOnly":true}}}`,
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

// invalidToken refuses an account whose token no bot can have. Nothing is asked of Telegram.
func invalidToken() *v1.SendResult {
	return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_INVALID_TOKEN, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
}

func unconfirmed() *v1.SendResult {
	return exchange.Unconfirmed(v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN)
}

func (a *Adapter) accountBot(token string) (*telego.Bot, bool) {
	if !ValidToken(token) {
		return nil, false
	}
	bot, err := a.bot(token)
	return bot, err == nil
}

// failure reads the error of a call to the Bot API.
func failure(err error) *v1.SendResult {
	var operation *net.OpError
	if errors.As(err, &operation) && operation.Op == "dial" {
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	}
	// telego wraps a nil error when an answer is neither ok nor says what went wrong.
	var api *telegoapi.Error
	// The Bot API documents no 408, 409 or 499 as the refusal of a message.
	if !errors.As(err, &api) || api == nil || !exchange.Refuses(api.ErrorCode) {
		return unconfirmed()
	}
	out := refusal(api.ErrorCode, strings.ToLower(api.Description))
	out.ErrorCode = int32(api.ErrorCode)
	if api.Parameters != nil && api.Parameters.RetryAfter > 0 && api.Parameters.RetryAfter <= 1<<31-1 {
		out.RetryAfter = &durationpb.Duration{Seconds: int64(api.Parameters.RetryAfter)}
	}
	return out
}

// refusal classifies a refusal of the Bot API by its description, and by its code when that says nothing known.
// https://core.telegram.org/bots/api#making-requests
func refusal(code int, description string) *v1.SendResult {
	switch {
	case code == http.StatusForbidden && strings.Contains(description, "bot was blocked by the user"):
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_BOT_BLOCKED, v1.FailureKind_FAILURE_KIND_DESTINATION)
	case strings.Contains(description, "chat not found"):
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_CHAT_NOT_FOUND, v1.FailureKind_FAILURE_KIND_DESTINATION)
	case strings.Contains(description, "user is deactivated"):
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_USER_DEACTIVATED, v1.FailureKind_FAILURE_KIND_DESTINATION)
	case strings.Contains(description, "bad webhook"):
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_BAD_WEBHOOK, v1.FailureKind_FAILURE_KIND_VALIDATION)
	case strings.Contains(description, "can't parse entities"):
		return exchange.Refused(v1.Diagnostic_DIAGNOSTIC_CANNOT_PARSE_ENTITIES, v1.FailureKind_FAILURE_KIND_CONTENT)
	}
	switch code {
	case http.StatusBadRequest:
		return exchange.RefusedFor(v1.FailureKind_FAILURE_KIND_VALIDATION)
	case http.StatusUnauthorized:
		return exchange.RefusedFor(v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	// A chat the bot may not write to: it was removed from it, or the person never started it. The bot still
	// writes to the others, so this is no missing permission of the account.
	case http.StatusForbidden:
		return exchange.RefusedFor(v1.FailureKind_FAILURE_KIND_DESTINATION)
	case http.StatusTooManyRequests:
		return exchange.RefusedFor(v1.FailureKind_FAILURE_KIND_THROTTLED)
	default:
		return exchange.RefusedFor(v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	}
}
