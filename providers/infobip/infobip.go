// Package infobip implements Infobip SMS and WhatsApp template sending, delivery reports and replies.
package infobip

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	client http.Client
}

// New creates an adapter that calls the base URL of each account.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: c}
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

func (a *Adapter) request(ctx context.Context, host, key, method, path string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+host+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "App "+key)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return resp.StatusCode, nil, errors.New("cannot read provider response")
	}
	return resp.StatusCode, body, nil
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
	name, key := host(req.GetCredentials()["baseUrl"]), req.GetCredentials()["apiKey"]
	from := req.GetSettings()["from"]
	if name == "" || !validKey(key) || req.GetSettingsVersion() != 1 || !validSender(from) ||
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
	payload, _ := json.Marshal(map[string]any{"messages": []any{message}})
	sent, err := a.send(ctx, name, key, "/sms/3/messages", payload)
	if err != nil {
		return nil, err
	}
	switch sent.outcome {
	case v1.SendOutcome_SEND_OUTCOME_ACCEPTED:
		return &v1.SendSMSResponse{Outcome: sent.outcome, MessageId: sent.messageID}, nil
	case v1.SendOutcome_SEND_OUTCOME_REFUSED:
		out := refused(diagnostic(sent.kind), sent.kind)
		out.ErrorCode = sent.status.ID
		return out, nil
	}
	return &v1.SendSMSResponse{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}, nil
}

// sendResult is what Infobip answered to the send of one message.
type sendResult struct {
	outcome   v1.SendOutcome
	messageID string
	kind      v1.FailureKind
	// status is the message status of a refusal, empty when the request as a whole was refused.
	status status
}

// send posts one message and reads the answer, which SMS and WhatsApp give alike. Its error is the
// context's.
func (a *Adapter) send(ctx context.Context, host, key, path string, payload []byte) (sendResult, error) {
	code, body, err := a.request(ctx, host, key, http.MethodPost, path, payload)
	if ctx.Err() != nil {
		return sendResult{}, ctx.Err()
	}
	if code >= 400 && code < 500 && code != http.StatusRequestTimeout {
		return sendResult{outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, kind: refusalKind(code)}, nil
	}
	var response struct {
		Messages []struct {
			ID     string `json:"messageId"`
			Status status `json:"status"`
		} `json:"messages"`
	}
	if err == nil && code == http.StatusOK && json.Unmarshal(body, &response) == nil && len(response.Messages) == 1 {
		sent := response.Messages[0]
		switch sent.Status.Group {
		case "PENDING", "ACCEPTED", "DELIVERED":
			if messageID.MatchString(sent.ID) {
				return sendResult{outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, messageID: sent.ID}, nil
			}
		case "REJECTED", "UNDELIVERABLE":
			return sendResult{
				outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, kind: statusFailure(sent.Status.Name), status: sent.Status,
			}, nil
		}
	}
	return sendResult{outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func refusalKind(code int) v1.FailureKind {
	switch code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	case http.StatusUnauthorized:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case http.StatusForbidden:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case http.StatusTooManyRequests:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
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

func diagnostic(kind v1.FailureKind) v1.Diagnostic {
	switch kind {
	case v1.FailureKind_FAILURE_KIND_AUTHENTICATION:
		return v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED
	case v1.FailureKind_FAILURE_KIND_PERMISSION:
		return v1.Diagnostic_DIAGNOSTIC_FORBIDDEN
	case v1.FailureKind_FAILURE_KIND_QUOTA:
		return v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED
	case v1.FailureKind_FAILURE_KIND_THROTTLED:
		return v1.Diagnostic_DIAGNOSTIC_THROTTLED
	default:
		return v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED
	}
}
