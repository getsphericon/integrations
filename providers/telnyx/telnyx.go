// Package telnyx implements Telnyx SMS sending, delivery reports and replies.
package telnyx

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"github.com/getsphericon/integrations"
	"io"
	"net/http"
	"regexp"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed telnyx.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const (
	ID       = "telnyx"
	endpoint = "https://api.telnyx.com/v2/"
)

// The values of the sender's senderKind setting.
const (
	senderNumber       = "number"
	senderAlphanumeric = "alphanumeric"
	senderProfile      = "profile"
)

var (
	apiKey       = regexp.MustCompile(`^[\x21-\x7e]+$`)
	number       = regexp.MustCompile(`^(\+[1-9][0-9]{6,14}|[1-9][0-9]{2,7})$`)
	phone        = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	alphanumeric = regexp.MustCompile(`^[A-Za-z0-9 ]{1,11}$`)
	hasLetter    = regexp.MustCompile(`[A-Za-z]`)
	uuid         = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
)

// validKey tells whether the API key can be sent in a header.
func validKey(key string) bool {
	return len(key) <= 4096 && apiKey.MatchString(key)
}

type Adapter struct {
	client http.Client
}

// New creates an adapter for Telnyx's API.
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
		ProviderId: ID, DisplayName: "Telnyx", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports and replies from your Telnyx account.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/telnyx",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:       []string{signatureHeader, timestampHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Prepare a sender", Body: "In the Telnyx portal, create a messaging profile under Messaging and assign your number to it. Add an alphanumeric sender ID to the profile if you send from a name."},
			{Title: "Copy the keys", Body: "Under Keys & Credentials, create an API key and copy the public key of the account."},
			{Title: "Receive replies", Body: "In the messaging profile, set the inbound webhook URL to the callback URL of the sender. That one webhook receives the replies to every number of the profile. Delivery reports need no setting: each message carries its own callback URL."},
		},
	}
}

// request calls Telnyx. A refusal keeps the body, which carries the error code.
func (a *Adapter) request(ctx context.Context, key, method, path string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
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
	const maxResponse = 512 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return resp.StatusCode, nil, errors.New("cannot read provider response")
	}
	return resp.StatusCode, body, nil
}

func validSender(settings map[string]string) bool {
	from := settings["from"]
	switch settings["senderKind"] {
	case senderNumber:
		return number.MatchString(from)
	case senderAlphanumeric:
		return alphanumeric.MatchString(from) && hasLetter.MatchString(from) && uuid.MatchString(settings["messagingProfileId"])
	case senderProfile:
		return uuid.MatchString(from)
	default:
		return false
	}
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	key := req.GetCredentials()["apiKey"]
	settings := req.GetSettings()
	if !validKey(key) || req.GetSettingsVersion() != 1 || !validSender(settings) ||
		!phone.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	message := map[string]any{"to": req.GetTo(), "text": req.GetBody()}
	switch settings["senderKind"] {
	case senderNumber:
		message["from"] = settings["from"]
	case senderAlphanumeric:
		message["from"] = settings["from"]
		message["messaging_profile_id"] = settings["messagingProfileId"]
	case senderProfile:
		message["messaging_profile_id"] = settings["from"]
	}
	if callback := req.GetDeliveryCallbackUrl(); callback != "" {
		message["webhook_url"] = callback
		// Delivery reports of this message go to the caller alone.
		message["use_profile_webhooks"] = false
	}
	payload, _ := json.Marshal(message)
	status, body, err := a.request(ctx, key, http.MethodPost, "messages", payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		code := errorCode(body)
		kind := refusalKind(status, code)
		out := refused(diagnostic(kind), kind)
		out.ErrorCode = int32(code)
		return out, nil
	}
	var accepted struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &accepted) != nil || !uuid.MatchString(accepted.Data.ID) {
		return &v1.SendSMSResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}, nil
	}
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: accepted.Data.ID}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

// errorCode is the numeric code of the first error Telnyx gave, zero when it gave none.
func errorCode(body []byte) int {
	var refusal struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &refusal) != nil || len(refusal.Errors) == 0 {
		return 0
	}
	return numericCode(refusal.Errors[0].Code)
}

func numericCode(code string) int {
	n, err := strconv.ParseInt(code, 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int(n)
}

// refusalKind classifies a refused send by Telnyx's messaging error code, then by the status.
// https://developers.telnyx.com/docs/messaging/messages/error-codes
func refusalKind(status, code int) v1.FailureKind {
	switch code {
	case 40300:
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	// The number types or the country of this recipient, which another recipient does not share.
	case 40301, 40309, 40310, 40319:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case 40302, 40316, 40322, 40328:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case 40305, 40306, 40307, 40312, 40314, 40315, 40320, 40321, 40325, 40331,
		20012, 20013, 20014:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case 20100, 40333:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	case 40318:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	}
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	case http.StatusUnauthorized:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case http.StatusPaymentRequired:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	case http.StatusForbidden:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case http.StatusTooManyRequests:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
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
