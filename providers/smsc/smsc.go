// Package smsc implements SMSC (smsc.ru) SMS sending, delivery statuses and replies.
package smsc

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed smsc.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const (
	ID       = "smsc"
	endpoint = "https://smsc.ru"
	// maxText is the most characters SMSC takes in one message.
	maxText = 1000
)

var (
	apiKey    = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)
	sender    = regexp.MustCompile(`^([ -~]{1,11}|[0-9]{12,15})$`)
	number    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	messageID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)
	// SMSC reads commands in a text: what follows a line of three tildes is a comment it does not send,
	// and a prefix such as __CALL__ or __PING__ makes the message a call, an e-mail, a request about
	// the number and the like. https://smsc.ru/api/http/
	command = regexp.MustCompile(`(^|[\r\n])[ \t]*~~~[ \t]*([\r\n]|$)|^\s*__[A-Za-z]+__`)
)

var errResponse = errors.New("smsc: cannot read the response")

type Provider struct {
	client http.Client
}

// New creates an adapter for SMSC.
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
		ProviderId: ID, DisplayName: "SMSC", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports and replies from your SMSC (smsc.ru) account.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/smsc",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In your SMSC account, create an API key (apikey). If the account limits the IP addresses that may call it, allow the address of this server."},
			{Title: "Register a sender name", Body: "Register the sender name in your SMSC account and wait until the operators of your recipients accept it."},
			{Title: "Turn test mode off", Body: "In the API settings of your account, leave the test mode (virtual sending without payment) unchecked. In that mode nothing is sent."},
			{Title: "Receive delivery reports and replies", Body: "In the user settings, set the handler address to the callback URL of the sender followed by ?charset=utf-8&sha1=SECRET, where SECRET is the callback secret. Do not add fmt. The account has one such address. Replies also need a rented number."},
		},
	}
}

// call posts a form to a method of the API and reads the JSON answer. The HTTP status is 0 when
// nothing answered.
func (a *Provider) call(ctx context.Context, key, path string, form url.Values, result any) (int, error) {
	// The key goes in the body, so that it stays out of addresses and their logs.
	form.Set("apikey", key)
	form.Set("fmt", "3")
	form.Set("charset", "utf-8")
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
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse || json.Unmarshal(body, result) != nil {
		return resp.StatusCode, errResponse
	}
	return resp.StatusCode, nil
}

// text is a value SMSC writes as a string or as a number.
type text string

func (t *text) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		var number json.Number
		if err := json.Unmarshal(raw, &number); err != nil {
			return err
		}
		value = number.String()
	}
	*t = text(value)
	return nil
}

func (a *Provider) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	key, from := req.GetCredentials()["apiKey"], req.GetSettings()["from"]
	if !apiKey.MatchString(key) || req.GetSettingsVersion() != 1 || !sender.MatchString(from) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	if !number.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	if utf8.RuneCountInString(req.GetBody()) > maxText || command.MatchString(req.GetBody()) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT, 0), nil
	}
	// SMSC's own ids are not unique, so each message gets a random one, which its reports carry.
	random := make([]byte, 16)
	_, _ = rand.Read(random)
	// The plus sign keeps SMSC from correcting the number.
	form := url.Values{"phones": {req.GetTo()}, "mes": {req.GetBody()}, "sender": {from}, "id": {hex.EncodeToString(random)}}
	var response struct {
		ID    text   `json:"id"`
		Count int    `json:"cnt"`
		Error string `json:"error"`
		Code  int    `json:"error_code"`
	}
	status, err := a.call(ctx, key, "/sys/send.php", form, &response)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		kind := httpFailure(status)
		return refused(diagnostic(kind), kind, 0), nil
	}
	if err == nil {
		if response.Code != 0 {
			kind := sendFailure(response.Code)
			return refused(diagnostic(kind), kind, response.Code), nil
		}
		if response.Error == "" && response.Count > 0 && messageID.MatchString(string(response.ID)) {
			return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: string(response.ID)}, nil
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

// sendFailure classifies the error_code of a send. 6 forbids by the text or by the sender name and
// does not say which, so it stays unspecified. https://smsc.ru/api/http/send/sms/
func sendFailure(code int) v1.FailureKind {
	switch code {
	case 1, 5:
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	case 2:
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case 3:
		return v1.FailureKind_FAILURE_KIND_QUOTA
	// Too many failed requests from the address, the same request within a minute, or too many at once.
	case 4, 9:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case 7, 8:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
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
