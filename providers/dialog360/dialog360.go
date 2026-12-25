// Package dialog360 implements WhatsApp template sending and webhooks through 360dialog, which passes
// Meta's Cloud API through.
package dialog360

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
	"github.com/getsphericon/integrations/internal/whatsappcloud"
)

//go:embed dialog360.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

const (
	ID       = "360dialog"
	endpoint = "https://waba-v2.360dialog.io/"
)

var (
	apiKey        = regexp.MustCompile(`^[\x21-\x7e]+$`)
	phoneNumber   = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	phoneNumberID = regexp.MustCompile(`^[0-9]{1,32}$`)
)

type Adapter struct {
	client http.Client
}

// New creates an adapter for 360dialog's API.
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
		ProviderId: ID, DisplayName: "WhatsApp (360dialog)", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send approved WhatsApp templates and receive delivery reports, replies and marketing preference changes through 360dialog.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/360dialog",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryChat()},
		RequestHeaders:       []string{signatureHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND},
		AccountSchemaJson:    accountSchema,
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the API key", Body: "In the 360dialog Hub, open the number under Channels and, under API Settings, generate a new API key. A new key revokes the earlier ones of the number. If the account has an IP allowlist, sends from any address outside it are refused."},
			{Title: "Receive events", Body: "In the API Settings of the number, set the webhook URL to the callback URL of the sender. Create the platform secret of your account under Settings, Webhook signature, and enter it here."},
			{Title: "Accept the marketing terms", Body: "Marketing templates go through Meta's Marketing Messages API. Accept its terms in the 360dialog Hub or in WhatsApp Manager before you send one."},
		},
	}
}

type account struct {
	key, phoneNumber string
}

func accountOf(credentials map[string]string) (account, bool) {
	a := account{key: credentials["apiKey"], phoneNumber: credentials["phoneNumber"]}
	return a, len(a.key) <= 4096 && apiKey.MatchString(a.key) && phoneNumber.MatchString(a.phoneNumber)
}

// call performs one authorized request and returns the status and the bounded body.
// A non-nil error means no usable response arrived.
func (a *Adapter) call(ctx context.Context, key, method, path string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("D360-API-KEY", key)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, errors.New("provider transport failure")
	}
	defer func() { _ = resp.Body.Close() }()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return resp.StatusCode, nil, errors.New("cannot read provider response")
	}
	return resp.StatusCode, data, nil
}

// refusalBody is what the error envelopes of 360dialog say. Meta's error object comes bare or under
// "detail", and 360dialog's own errors are a string under "error" or under "meta".
// https://docs.360dialog.com/docs/messaging-api/api-reference/marketing-messages
// https://docs.360dialog.com/partner/messaging/template-messages/create-and-manage-template-messages
type refusalBody struct {
	Error  json.RawMessage `json:"error"`
	Code   json.RawMessage `json:"code"`
	Detail struct {
		Error metaError `json:"error"`
	} `json:"detail"`
	Meta struct {
		DeveloperMessage string `json:"developer_message"`
	} `json:"meta"`
}

type metaError struct {
	Code *int `json:"code"`
}

// refusalOf classifies a refused request by Meta's code, then by what 360dialog says of its own
// refusals, then by the status. The code is zero when the body carries none.
func refusalOf(status int, body []byte) (whatsappcloud.Failure, int) {
	var refused refusalBody
	// A field of another shape leaves the others read.
	_ = json.Unmarshal(body, &refused)
	var bare metaError
	var message string
	_ = json.Unmarshal(refused.Error, &bare)
	_ = json.Unmarshal(refused.Error, &message)
	code := 0
	for _, found := range []*int{bare.Code, refused.Detail.Error.Code} {
		if found == nil {
			continue
		}
		code = *found
		if f, known := whatsappcloud.Classify(code); known {
			return f, code
		}
		break
	}
	text := strings.ToLower(message + " " + refused.Meta.DeveloperMessage)
	quota := whatsappcloud.Failure{Diagnostic: v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, Kind: v1.FailureKind_FAILURE_KIND_QUOTA}
	throttled := whatsappcloud.Failure{Diagnostic: v1.Diagnostic_DIAGNOSTIC_THROTTLED, Kind: v1.FailureKind_FAILURE_KIND_THROTTLED}
	switch {
	case string(refused.Code) == `"insufficient_balance"`:
		return quota, code
	// 360dialog answers these two with status 400 and no code.
	// https://docs.360dialog.com/docs/support/api-error-message-list
	case status == http.StatusBadRequest && strings.Contains(text, "due to lack of payment"):
		return quota, code
	case status == http.StatusBadRequest && strings.Contains(text, "exceeded the endpoint rate limit"):
		return throttled, code
	case status == http.StatusUnauthorized:
		return whatsappcloud.Failure{Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, Kind: v1.FailureKind_FAILURE_KIND_AUTHENTICATION}, code
	case status == http.StatusForbidden:
		return whatsappcloud.Failure{Diagnostic: v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, Kind: v1.FailureKind_FAILURE_KIND_PERMISSION}, code
	case status == http.StatusTooManyRequests:
		return throttled, code
	}
	return whatsappcloud.Failure{Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, Kind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS}, code
}
