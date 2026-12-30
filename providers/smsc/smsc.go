// Package smsc implements SMSC (smsc.ru) SMS sending, delivery statuses and replies.
package smsc

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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

type Adapter struct {
	service *exchange.Service
}

// New creates an adapter for SMSC.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, Callbacks: adapter, Connection: adapter}
}

// responseCode is the error_code of an answer, zero when it has none. SMSC answers an error with status
// 200. https://smsc.ru/api/http/
func responseCode(answer exchange.Answer) int {
	var body struct {
		Code int `json:"error_code"`
	}
	if answer.Status != http.StatusOK || json.Unmarshal(answer.Body, &body) != nil {
		return 0
	}
	return body.Code
}

func explain(answer exchange.Answer) *v1.Issue {
	code := responseCode(answer)
	issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: int32(code)}
	switch code {
	case 0:
		return nil
	case 2:
		issue.Kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	case 4, 9:
		issue.Kind = v1.IssueKind_ISSUE_KIND_THROTTLED
	}
	return issue
}

func (*Adapter) Manifest() *v1.ProviderManifest {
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

// call posts a form to a method of the API and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, key, path string, form url.Values, output any) (exchange.Answer, error) {
	// The key goes in the body, so that it stays out of addresses and their logs.
	form.Set("apikey", key)
	form.Set("fmt", "3")
	form.Set("charset", "utf-8")
	return a.service.Do(a.service.Request(ctx).SetFormDataFromValues(form), http.MethodPost, endpoint+path, output)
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

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	key, from := req.GetAccount().GetCredentials().GetValues()["apiKey"], req.GetSettings()["from"]
	if !apiKey.MatchString(key) || req.GetAccount().GetSettingsVersion() != 1 || !sender.MatchString(from) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if !number.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if utf8.RuneCountInString(req.GetBody()) > maxText || command.MatchString(req.GetBody()) {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT), nil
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
	}
	answer, err := a.call(ctx, key, "/sys/send.php", form, &response)
	if err != nil {
		return nil, err
	}
	code := responseCode(answer)
	if code == 0 && answer.Issue == nil && answer.Status == http.StatusOK && response.Error == "" &&
		response.Count > 0 && messageID.MatchString(string(response.ID)) {
		return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: string(response.ID)}, nil
	}
	failure := answer.Failure()
	if code != 0 {
		failure = exchange.Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, RetryAfter: answer.Issue.GetRetryAfter()}.
			As(sendFailure(code))
	}
	return &v1.SendSMSResponse{
		Outcome: failure.Outcome, Diagnostic: failure.Diagnostic, FailureKind: failure.Kind,
		ErrorCode: int32(code), RetryAfter: failure.RetryAfter,
	}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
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
