// Package vonage implements outbound SMS using the Vonage Messages API.
package vonage

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	client   http.Client
	endpoint string
}

// New creates an SMS adapter. The endpoint is a full Messages API URL. An empty
// endpoint uses the production URL. Overrides support controlled fixtures.
func New(client *http.Client, endpoint string) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	config := *client
	// A redirect can replay the SMS POST or expose credentials to another endpoint.
	config.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Adapter{client: config, endpoint: endpoint}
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
	key, secret, from := sms.GetApiKey(), sms.GetApiSecret(), sms.GetFrom()
	if sms.GetSettingsVersion() != 0 {
		key, secret, from = sms.GetCredentials()["apiKey"], sms.GetCredentials()["apiSecret"], sms.GetSettings()["from"]
	}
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
	payload, err := json.Marshal(message)
	if err != nil {
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, integrationv1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(payload))
	if err != nil {
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_ENDPOINT, integrationv1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.SetBasicAuth(key, secret)

	response, err := a.client.Do(request)
	if err != nil {
		return transportFailure(ctx)
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = response.Body.Close()
	}()
	if response.StatusCode != http.StatusAccepted {
		return classifyStatus(response.StatusCode), nil
	}

	const maxResponseBytes = 16 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return transportFailure(ctx)
	}
	var result struct {
		MessageID string `json:"message_uuid"`
	}
	if len(body) > maxResponseBytes || json.Unmarshal(body, &result) != nil || !messageID.MatchString(result.MessageID) {
		return unconfirmed(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE), nil
	}
	return &integrationv1.SendSMSResponse{
		Outcome:   integrationv1.SendOutcome_SEND_OUTCOME_ACCEPTED,
		MessageId: result.MessageID,
	}, nil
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

func transportFailure(ctx context.Context) (*integrationv1.SendSMSResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return unconfirmed(integrationv1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT), nil
}

func classifyStatus(status int) *integrationv1.SendSMSResponse {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, integrationv1.FailureKind_FAILURE_KIND_VALIDATION)
	case http.StatusUnauthorized:
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, integrationv1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	case http.StatusPaymentRequired:
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, integrationv1.FailureKind_FAILURE_KIND_QUOTA)
	case http.StatusForbidden:
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_FORBIDDEN, integrationv1.FailureKind_FAILURE_KIND_PERMISSION)
	case http.StatusTooManyRequests:
		return refused(integrationv1.Diagnostic_DIAGNOSTIC_THROTTLED, integrationv1.FailureKind_FAILURE_KIND_THROTTLED)
	default:
		return unconfirmed(integrationv1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS)
	}
}

func refused(diagnostic integrationv1.Diagnostic, kind integrationv1.FailureKind) *integrationv1.SendSMSResponse {
	return &integrationv1.SendSMSResponse{
		Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_REFUSED,
		Diagnostic:  diagnostic,
		FailureKind: kind,
	}
}

func unconfirmed(diagnostic integrationv1.Diagnostic) *integrationv1.SendSMSResponse {
	return &integrationv1.SendSMSResponse{
		Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic:  diagnostic,
		FailureKind: integrationv1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}
