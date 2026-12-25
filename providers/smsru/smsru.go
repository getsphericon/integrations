// Package smsru implements SMS.ru SMS sending and delivery statuses.
package smsru

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed smsru.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const (
	ID       = "smsru"
	endpoint = "https://sms.ru"
	// statusOK is the code of an accepted request and of a queued message.
	statusOK = 100
	// serverError is SMS.ru's own failure, after which the request may or may not have been taken.
	serverError = 500
)

var (
	apiID     = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
	sender    = regexp.MustCompile(`^[A-Za-z0-9 ._&-]{1,11}$`)
	number    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	messageID = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)
)

var errResponse = errors.New("smsru: cannot read the response")

type Provider struct {
	client http.Client
}

// New creates an adapter for SMS.ru.
func New(client *http.Client) *Provider {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	// A redirect could replay a send or carry the key to another host.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Provider{client: c}
}

func (*Provider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "SMS.ru", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports from your SMS.ru account.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/smsru",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the API ID", Body: "Sign in to SMS.ru and copy the api_id shown on the main page of your account."},
			{Title: "Add a sender name", Body: "Under Senders, request a sender name and wait until the operators of your recipients approve it."},
			{Title: "Receive delivery reports", Body: "Under API Callback, add the https callback URL of the sender. SMS.ru sends the reports of the whole account to every address listed there."},
		},
	}
}

// call posts a form to a method and reads the JSON answer. The HTTP status is 0 when nothing
// answered.
func (a *Provider) call(ctx context.Context, key, path string, form url.Values, result any) (int, error) {
	if form == nil {
		form = url.Values{}
	}
	// The key goes in the body, so that it stays out of addresses and their logs.
	form.Set("api_id", key)
	form.Set("json", "1")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, errResponse
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, errResponse
	}
	const maxResponse = 128 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse || json.Unmarshal(body, result) != nil {
		return resp.StatusCode, errResponse
	}
	return resp.StatusCode, nil
}

// verdict is the outcome of a request, or of one message or number in it.
type verdict struct {
	Status string `json:"status"`
	Code   int    `json:"status_code"`
}

// refused tells whether SMS.ru said it did not do what was asked.
func (v verdict) refused() bool {
	return v.Status == "ERROR" && v.Code != 0 && v.Code != serverError
}

func (a *Provider) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	key, from := req.GetCredentials()["apiId"], req.GetSettings()["from"]
	if !apiID.MatchString(key) || req.GetSettingsVersion() != 1 || !sender.MatchString(from) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	if !number.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	// The test parameter, under which nothing is sent, is never set.
	form := url.Values{"to": {strings.TrimPrefix(req.GetTo(), "+")}, "msg": {req.GetBody()}, "from": {from}}
	var response struct {
		verdict
		SMS map[string]struct {
			verdict
			ID string `json:"sms_id"`
		} `json:"sms"`
	}
	status, err := a.call(ctx, key, "/sms/send", form, &response)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		kind := httpFailure(status)
		return refused(diagnostic(kind), kind, 0), nil
	}
	if err == nil {
		if response.refused() {
			return refusal(response.Code), nil
		}
		// One number was asked for, however SMS.ru writes it back.
		if response.Status == "OK" && len(response.SMS) == 1 {
			for _, message := range response.SMS {
				if message.refused() {
					return refusal(message.Code), nil
				}
				if message.Status == "OK" && message.Code == statusOK && messageID.MatchString(message.ID) {
					return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: message.ID}, nil
				}
			}
		}
	}
	return &v1.SendSMSResponse{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind, code int) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{
		Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: int32(code),
	}
}

func refusal(code int) *v1.SendSMSResponse {
	kind := sendFailure(code)
	return refused(diagnostic(kind), kind, code)
}

// sendFailure classifies a status_code of a refusal. https://sms.ru/api/send
func sendFailure(code int) v1.FailureKind {
	switch code {
	case 200, 300, 301:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case 221, 302:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	// 206 is the account's limit for the day.
	case 201, 206:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	// 204 is the sender not connected at the operator of this number, which another number may not be
	// of. 209 is the account's own stop list, whose entries say any reason. 230 and 232 are the day's
	// limits of this number.
	case 202, 204, 207, 209, 214, 230, 232, 550:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	// SMS.ru's own list, after the person's complaint about spam.
	case 215:
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case 205, 216, 217, 218, 222:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	// 220 is the service being unavailable for a while.
	case 220, 231, 233, 501, 502, 503, 504, 505, 506, 508, 509:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case 203, 208, 210, 211, 212, 213, 507:
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}

func httpFailure(status int) v1.FailureKind {
	switch status {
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
