// Package twilio implements Twilio SMS sending and callbacks.
package twilio

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"github.com/getsphericon/integrations"
	"github.com/twilio/twilio-go/client"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed twilio.png
var twilioLogo string

const ID = "twilio"
const DefaultAPIURL = "https://api.twilio.com"

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

var (
	accountSID   = regexp.MustCompile(`^AC[0-9a-fA-F]{32}$`)
	keySID       = regexp.MustCompile(`^SK[0-9a-fA-F]{32}$`)
	serviceSID   = regexp.MustCompile(`^MG[0-9a-fA-F]{32}$`)
	messageSID   = regexp.MustCompile(`^(SM|MM)[0-9a-fA-F]{32}$`)
	alphanumeric = regexp.MustCompile(`^[A-Za-z0-9 ]{1,11}$`)
	hasLetter    = regexp.MustCompile(`[A-Za-z]`)
	phone        = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

type Adapter struct {
	client         http.Client
	api, messaging string
}

// New uses Twilio's production endpoints unless a fixture endpoint is supplied.
func New(client *http.Client, endpoint string) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	cfg := *client
	cfg.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if endpoint != "" && strings.TrimRight(endpoint, "/") != "https://api.twilio.com" {
		endpoint = strings.TrimRight(endpoint, "/")
		return &Adapter{client: cfg, api: endpoint, messaging: endpoint}
	}
	return &Adapter{client: cfg, api: "https://api.twilio.com", messaging: "https://messaging.twilio.com"}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(twilioLogo),
		ProviderId: ID, DisplayName: "Twilio", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:      "Send SMS and receive delivery reports and replies from your Twilio account.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/twilio",
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:   []string{client.SignatureHeader},
		Capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK, v1.Capability_CAPABILITY_HOOK_SETUP,
		},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
	}
}

type authorization struct {
	account, user, secret string
}

func auth(credentials map[string]string) (authorization, bool) {
	account := credentials["accountSid"]
	if !accountSID.MatchString(account) {
		return authorization{}, false
	}
	key := credentials["apiKeySid"]
	if key != "" {
		secret := credentials["apiKeySecret"]
		return authorization{account, key, secret}, keySID.MatchString(key) && secret != ""
	}
	secret := credentials["authToken"]
	return authorization{account, account, secret}, secret != ""
}

func (a *Adapter) call(ctx context.Context, auth authorization, method, endpoint string, data url.Values, result any) (int, error) {
	status, _, err := a.callCode(ctx, auth, method, endpoint, data, result)
	return status, err
}

// callCode is call that also answers the numeric error code Twilio gave with a refusal, zero when
// the status is not a refusal or Twilio gave none.
func (a *Adapter) callCode(ctx context.Context, auth authorization, method, endpoint string, data url.Values, result any) (int, int32, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return 0, 0, err
	}
	req.SetBasicAuth(auth.user, auth.secret)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	const limit = 512 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return resp.StatusCode, 0, errors.New("cannot read provider response")
	}
	var refusal struct {
		Code int `json:"code"`
	}
	var code int32
	if resp.StatusCode >= 400 && json.Unmarshal(body, &refusal) == nil && refusal.Code >= 10000 && refusal.Code <= 99999 {
		code = int32(refusal.Code)
	}
	if err := json.Unmarshal(body, result); err != nil {
		return resp.StatusCode, code, errors.New("cannot decode provider response")
	}
	return resp.StatusCode, code, nil
}

func (a *Adapter) accountURL(account string) string {
	return a.api + "/2010-04-01/Accounts/" + account
}

// Sender is the kind of a Twilio sender, the value of the account's senderKind setting.
type Sender string

const (
	SenderNumber       Sender = "number"
	SenderService      Sender = "service"
	SenderAlphanumeric Sender = "alphanumeric"
)

// SenderKind identifies the Twilio sender type from its value, empty when it names no sender.
func SenderKind(from string) Sender {
	switch {
	case phone.MatchString(from):
		return SenderNumber
	case serviceSID.MatchString(from):
		return SenderService
	case alphanumeric.MatchString(from) && hasLetter.MatchString(from):
		return SenderAlphanumeric
	default:
		return ""
	}
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	credentials, ok := auth(req.GetCredentials())
	from := req.GetSettings()["from"]
	kind := Sender(req.GetSettings()["senderKind"])
	if !ok || req.GetSettingsVersion() != 1 || req.GetTo() == "" || req.GetBody() == "" ||
		kind == "" || SenderKind(from) != kind {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	data := url.Values{"To": {req.GetTo()}, "Body": {req.GetBody()}}
	if callback := req.GetDeliveryCallbackUrl(); callback != "" {
		data.Set("StatusCallback", callback)
	}
	if kind == SenderService {
		data.Set("MessagingServiceSid", from)
	} else {
		data.Set("From", from)
	}
	var response struct {
		SID  string `json:"sid"`
		Code int    `json:"code"`
	}
	status, err := a.call(ctx, credentials, http.MethodPost, a.accountURL(credentials.account)+"/Messages.json", data, &response)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 {
		out := refusal(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, classify(status, response.Code, kind))
		if response.Code >= 10000 && response.Code <= 99999 {
			out.ErrorCode = int32(response.Code)
		}
		return out, nil
	}
	if err != nil || status != http.StatusCreated || !messageSID.MatchString(response.SID) {
		return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS}, nil
	}
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: response.SID}, nil
}

func refusal(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func classify(status, code int, kind Sender) v1.FailureKind {
	if code == 21606 && kind == SenderAlphanumeric && status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	}
	return Failure(status, code)
}

// Failure classifies a Twilio error code and HTTP status.
func Failure(status, code int) v1.FailureKind {
	switch status {
	case http.StatusUnauthorized:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case http.StatusForbidden:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case http.StatusTooManyRequests:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	}
	switch code {
	case 20003, 20005:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case 21212, 21606, 21659, 21660, 21701, 21704:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case 20429, 21611, 14107:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case 21211, 21408, 21608, 21612:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case 21610:
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case 21614, 30005, 30006:
		return v1.FailureKind_FAILURE_KIND_DEAD_NUMBER
	case 30007:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	default:
		return v1.FailureKind_FAILURE_KIND_AMBIGUOUS
	}
}
