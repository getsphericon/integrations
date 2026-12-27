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

type result struct {
	outcome    v1.SendOutcome
	code       int32
	diagnostic v1.Diagnostic
	retryAfter *durationpb.Duration
}

func refused(code int32, diagnostic v1.Diagnostic) result {
	return result{outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, code: code, diagnostic: diagnostic}
}

func unconfirmed() result {
	return result{outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN}
}

func (a *Adapter) accountBot(token string) (*telego.Bot, bool) {
	if !ValidToken(token) {
		return nil, false
	}
	bot, err := a.bot(token)
	return bot, err == nil
}

func failure(err error) result {
	var operation *net.OpError
	if errors.As(err, &operation) && operation.Op == "dial" {
		return refused(0, v1.Diagnostic_DIAGNOSTIC_NOT_CONNECTED)
	}
	// telego wraps a nil error when an answer is neither ok nor says what went wrong.
	var api *telegoapi.Error
	if !errors.As(err, &api) || api == nil || api.ErrorCode < 400 || api.ErrorCode >= 500 {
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
		out.retryAfter = &durationpb.Duration{Seconds: int64(api.Parameters.RetryAfter)}
	}
	return out
}
