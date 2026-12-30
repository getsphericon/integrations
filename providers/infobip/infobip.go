// Package infobip implements Infobip SMS and WhatsApp template sending, delivery reports and replies.
package infobip

import (
	"context"
	_ "embed"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed infobip.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

//go:embed schema/whatsapp-send.json
var whatsAppSchema string

const ID = "infobip"

var (
	// Every account has a subdomain of Infobip's own, with a region after "api" outside Europe.
	// Nothing else may receive the API key.
	apiHost      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.api(-[a-z]{2,4}[0-9]?)?\.infobip\.com$`)
	apiKey       = regexp.MustCompile(`^[\x21-\x7e]+$`)
	number       = regexp.MustCompile(`^\+?[1-9][0-9]{6,14}$`)
	shortCode    = regexp.MustCompile(`^[1-9][0-9]{2,7}$`)
	alphanumeric = regexp.MustCompile(`^[A-Za-z0-9 ]{1,11}$`)
	hasLetter    = regexp.MustCompile(`[A-Za-z]`)
	messageID    = regexp.MustCompile(`^[\x21-\x7e]{1,200}$`)
)

// validKey tells whether the API key can be sent in a header.
func validKey(key string) bool {
	return len(key) <= 4096 && apiKey.MatchString(key)
}

type Adapter struct {
	service *exchange.Service
}

// New creates an adapter that calls the base URL of each account.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, WhatsApp: adapter, Callbacks: adapter, Connection: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "Infobip", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:      "Send SMS and approved WhatsApp templates and receive delivery reports and replies from your Infobip account.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/infobip",
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS(), integrations.CategoryChat()},
		RequestHeaders:   []string{signatureHeader},
		Capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_WHATSAPP_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK,
		},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson: map[string]string{
			v1.Capability_CAPABILITY_SMS_SEND.String():      smsSchema,
			v1.Capability_CAPABILITY_WHATSAPP_SEND.String(): whatsAppSchema,
		},
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In the Infobip web interface, create an API key with the scope sms:message:send for SMS, whatsapp:message:send for WhatsApp, and copy the base URL of your account."},
			{Title: "Sign the callbacks", Body: "Under Developer Tools, Subscriptions Management, create HMAC authentication settings with the algorithm HMAC_SHA_256 and keep the signature header X-Hub-Signature. Create a notification profile for the callback URL of the sender that uses them. Infobip signs nothing without it."},
			{Title: "Receive SMS replies", Body: "Add an SMS subscription for inbound messages with that notification profile, add a resource filter with the number of the sender to it, and set the inbound action of that number to apply the subscription."},
			{Title: "Receive WhatsApp events", Body: "Add a WhatsApp subscription with the delivery, seen, inbound message and marketing subscription update events and the notification profile that signs, for the callback URL of the WhatsApp sender. Set the inbound action of that number to apply the subscription. Templates with quick-reply buttons are not supported."},
		},
	}
}

// host is the account's API host, or empty when the base URL is not one of Infobip's.
func host(baseURL string) string {
	if !apiHost.MatchString(baseURL) {
		return ""
	}
	return baseURL
}

// call sends one request with the account's key to its host and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, host, key, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthScheme("App").SetAuthToken(key)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, "https://"+host+path, output)
}

func validSender(from string) bool {
	return number.MatchString(from) || shortCode.MatchString(from) ||
		(alphanumeric.MatchString(from) && hasLetter.MatchString(from))
}

type status struct {
	ID    int32  `json:"id"`
	Group string `json:"groupName"`
	Name  string `json:"name"`
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	credentials := req.GetAccount().GetCredentials().GetValues()
	name, key := host(credentials["baseUrl"]), credentials["apiKey"]
	from := req.GetSettings()["from"]
	if name == "" || !validKey(key) || req.GetAccount().GetSettingsVersion() != 1 || !validSender(from) ||
		!number.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	message := map[string]any{
		"sender":       strings.TrimPrefix(from, "+"),
		"destinations": []map[string]string{{"to": strings.TrimPrefix(req.GetTo(), "+")}},
		"content":      map[string]string{"text": req.GetBody()},
	}
	if callback := req.GetDeliveryCallbackUrl(); callback != "" {
		message["webhooks"] = map[string]any{
			"delivery":    map[string]string{"url": callback},
			"contentType": "application/json",
		}
	}
	sent, err := a.send(ctx, name, key, "/sms/3/messages", map[string]any{"messages": []any{message}})
	if err != nil {
		return nil, err
	}
	if sent.messageID != "" {
		return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: sent.messageID}, nil
	}
	return &v1.SendSMSResponse{
		Outcome: sent.failure.Outcome, Diagnostic: sent.failure.Diagnostic, FailureKind: sent.failure.Kind,
		ErrorCode: sent.status.ID, RetryAfter: sent.failure.RetryAfter,
	}, nil
}

// sendResult is what Infobip answered to the send of one message.
type sendResult struct {
	// messageID is that of an accepted message, empty when failure tells why it was not.
	messageID string
	failure   exchange.Failure
	// status is the message status of a refusal, empty when the request as a whole was refused.
	status status
}

// send posts one message and reads the answer, which SMS and WhatsApp give alike.
func (a *Adapter) send(ctx context.Context, host, key, path string, input any) (sendResult, error) {
	var response struct {
		Messages []struct {
			ID     string `json:"messageId"`
			Status status `json:"status"`
		} `json:"messages"`
	}
	answer, err := a.call(ctx, host, key, http.MethodPost, path, input, &response)
	if err != nil {
		return sendResult{}, err
	}
	if answer.Issue == nil && answer.Status == http.StatusOK && len(response.Messages) == 1 {
		sent := response.Messages[0]
		switch sent.Status.Group {
		case "PENDING", "ACCEPTED", "DELIVERED":
			if messageID.MatchString(sent.ID) {
				return sendResult{messageID: sent.ID}, nil
			}
		case "REJECTED", "UNDELIVERABLE":
			failure := exchange.Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED}
			return sendResult{failure: failure.As(statusFailure(sent.Status.Name)), status: sent.Status}, nil
		}
	}
	return sendResult{failure: answer.Failure()}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

// statusFailure classifies the name of a message status.
// https://www.infobip.com/docs/developer-resources/api-fundamentals/message-status-codes
func statusFailure(name string) v1.FailureKind {
	switch name {
	case "REJECTED_NOT_ENOUGH_CREDITS", "REJECTED_PREPAID_PACKAGE_EXPIRED":
		return v1.FailureKind_FAILURE_KIND_QUOTA
	// REJECTED_ROUTE_NOT_AVAILABLE is left unclassified: it speaks of the account's routes without
	// saying whether another recipient has one.
	case "REJECTED_SOURCE", "REJECTED_SENDER":
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	// A block list and a do-not-disturb registry hold more than the person's own opt-out. The network
	// of one recipient, a test account's unregistered number and the flooding filter, which counts
	// the messages to one number, refuse that recipient alone.
	case "REJECTED_DESTINATION", "REJECTED_PREFIX_MISSING", "REJECTED_DESTINATION_BLOCKLISTED", "REJECTED_DND",
		"REJECTED_NETWORK", "REJECTED_DESTINATION_NOT_REGISTERED", "REJECTED_FLOODING_FILTER":
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case "REJECTED_MESSAGE_TOO_LONG":
		return v1.FailureKind_FAILURE_KIND_CONTENT
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
