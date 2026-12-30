// Package vonage implements outbound SMS using the Vonage Messages API.
package vonage

import (
	"context"
	_ "embed"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed vonage.png
var vonageLogo string

const (
	ID              = "vonage"
	defaultEndpoint = "https://api.nexmo.com/v1/messages"
)

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSendSchema string

var messageID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type Adapter struct {
	service  *exchange.Service
	endpoint string
}

// New creates an SMS adapter. The endpoint is a full Messages API URL. An empty
// endpoint uses the production URL. Overrides support controlled fixtures.
func New(client *http.Client, endpoint string) integrations.Provider {
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	adapter := &Adapter{service: exchange.New(client), endpoint: endpoint}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, Callbacks: adapter, Connection: adapter}
}

func (a *Adapter) Manifest() *integrationv1.ProviderManifest {
	return &integrationv1.ProviderManifest{
		LogoPng:         []byte(vonageLogo),
		ProviderId:      ID,
		DisplayName:     "Vonage",
		Capabilities:    []integrationv1.Capability{integrationv1.Capability_CAPABILITY_SMS_SEND, integrationv1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		AccountSchemaJson: accountSchema,
		UseSchemasJson: map[string]string{
			integrationv1.Capability_CAPABILITY_SMS_SEND.String(): smsSendSchema,
		},
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/vonage",
		Description:          "Send SMS with your Vonage account.",
		Maturity:             integrationv1.Maturity_MATURITY_BETA,
		Categories:           []*integrationv1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:       []string{"Authorization"},
		RequiredCapabilities: []integrationv1.Capability{integrationv1.Capability_CAPABILITY_SMS_SEND},
	}
}

func (a *Adapter) SendSMS(ctx context.Context, sms *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credentials := sms.GetAccount().GetCredentials().GetValues()
	key, secret, from := credentials["apiKey"], credentials["apiSecret"], sms.GetSettings()["from"]
	if key == "" || secret == "" || from == "" {
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, integrationv1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}

	if sms.GetTo() == "" || sms.GetBody() == "" {
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, integrationv1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}

	message := outboundSMS{
		To:          strings.TrimPrefix(sms.GetTo(), "+"),
		From:        strings.TrimPrefix(from, "+"),
		Text:        sms.GetBody(),
		Channel:     "sms",
		MessageType: "text",
	}
	if hook := sms.GetDeliveryCallbackUrl(); hook != "" {
		message.WebhookURL = hook
		message.WebhookVersion = "v1"
	}
	if _, err := url.Parse(a.endpoint); err != nil {
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_ENDPOINT, integrationv1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	var result struct {
		MessageID string `json:"message_uuid"`
	}
	answer, err := a.call(ctx, key, secret, http.MethodPost, a.endpoint, message, &result)
	if err != nil {
		return nil, err
	}
	if answer.Issue == nil && answer.Status == http.StatusAccepted && messageID.MatchString(result.MessageID) {
		return &integrationv1.SendSMSResponse{
			Outcome:   integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED,
			MessageId: result.MessageID,
		}, nil
	}
	failure := answer.Failure()
	// Vonage answers both for a message it does not take as written.
	// https://developer.vonage.com/en/api/messages
	if answer.Status == http.StatusBadRequest || answer.Status == http.StatusUnprocessableEntity {
		failure.Diagnostic = integrationv1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE
	}
	return &integrationv1.SendSMSResponse{
		Outcome: failure.Outcome, Diagnostic: failure.Diagnostic, FailureKind: failure.Kind, RetryAfter: failure.RetryAfter,
	}, nil
}

// call sends one request with the account's key and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, key, secret, method, address string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetBasicAuth(key, secret)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, address, output)
}

type outboundSMS struct {
	To             string `json:"to"`
	From           string `json:"from"`
	Text           string `json:"text"`
	Channel        string `json:"channel"`
	MessageType    string `json:"message_type"`
	WebhookURL     string `json:"webhook_url,omitempty"`
	WebhookVersion string `json:"webhook_version,omitempty"`
}

func refused(diagnostic integrationv1.Diagnostic, kind integrationv1.FailureKind) *integrationv1.SendSMSResponse {
	return &integrationv1.SendSMSResponse{
		Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_REFUSED,
		Diagnostic:  diagnostic,
		FailureKind: kind,
	}
}
