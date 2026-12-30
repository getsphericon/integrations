// Package bird implements Bird SMS sending, delivery reports, replies and opt-outs.
package bird

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed bird.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const ID = "bird"

// The regions of a Bird workspace, each with its own API host.
// https://bird.com/docs/api/regions
const (
	regionUS = "us1"
	regionEU = "eu1"
)

// The values of the sender's senderKind setting.
const (
	senderNumber       = "number"
	senderAlphanumeric = "alphanumeric"
	senderProfile      = "profile"
)

const (
	defaultCategory = "marketing"
	// requestInProgress is Bird's E01004.
	requestInProgress = 1004
)

var (
	apiKey       = regexp.MustCompile(`^[\x21-\x7e]+$`)
	number       = regexp.MustCompile(`^(\+[1-9][0-9]{6,14}|[1-9][0-9]{2,7})$`)
	phone        = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	alphanumeric = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{1,9}[A-Za-z0-9]$`)
	hasLetter    = regexp.MustCompile(`[A-Za-z]`)
	profileID    = regexp.MustCompile(`^mpr_[0-9a-hjkmnp-tv-z]{26}$`)
	messageID    = regexp.MustCompile(`^sms_[0-9a-hjkmnp-tv-z]{26}$`)
	workspaceID  = regexp.MustCompile(`^ws_[0-9a-hjkmnp-tv-z]{26}$`)
)

type Adapter struct {
	service *exchange.Service
}

// New creates an adapter for Bird's API.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, Callbacks: adapter, Connection: adapter}
}

// explain reads 421, with which the host of another region than the key's answers.
// https://bird.com/docs/api/authentication
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status == http.StatusMisdirectedRequest {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return nil
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "Bird", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports, replies and opt-outs from your Bird workspace.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/bird",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:       scheme.RequestHeaders(),
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Prepare a sender", Body: "In the Bird dashboard, add a sender under SMS, Senders, and allow the countries you send to under SMS, Destinations."},
			{Title: "Create an API key", Body: "Under Platform tools, Developer tools, API keys, create a key with the scopes sms:write and workspace:read."},
			{Title: "Receive reports, replies and opt-outs", Body: "Under Platform tools, Webhooks, create an endpoint with the callback URL of the sender and subscribe it to exactly these events: sms.delivered, sms.undelivered, sms.failed, sms.rejected, sms.expired, sms.received, sms_suppression.created. Copy the signing secret, which Bird shows once. Leave the callback URLs of your messaging profiles empty, or their events skip the endpoint."},
		},
	}
}

// validKey tells whether the API key can be sent to the region. A key names its region after bk_,
// and the other region's host refuses it.
// https://bird.com/docs/api/authentication
func validKey(region, key string) bool {
	var other string
	switch region {
	case regionUS:
		other = regionEU
	case regionEU:
		other = regionUS
	default:
		return false
	}
	return len(key) <= 4096 && apiKey.MatchString(key) && !strings.HasPrefix(key, "bk_"+other+"_")
}

// call calls the API of a region that validKey accepted and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, region, key, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(key)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, "https://"+region+".platform.bird.com/v1/"+path, output)
}

// message is the send request without its recipient and text, or nil when the sender settings are
// incomplete.
func message(settings map[string]string) map[string]any {
	category := settings["category"]
	switch category {
	case "":
		category = defaultCategory
	case defaultCategory, "transactional", "authentication", "service":
	default:
		return nil
	}
	out := map[string]any{"category": category}
	from := settings["from"]
	switch settings["senderKind"] {
	case senderNumber:
		if !number.MatchString(from) {
			return nil
		}
		out["from"] = from
	case senderAlphanumeric:
		if !alphanumeric.MatchString(from) || !hasLetter.MatchString(from) {
			return nil
		}
		out["from"] = from
	case senderProfile:
		if !profileID.MatchString(from) {
			return nil
		}
		out["messaging_profile_id"] = from
		// A null URL opts the message out of the profile's callback URL, which would keep its reports
		// from the workspace endpoint. https://bird.com/docs/guides/sms/callbacks
		out["options"] = map[string]any{"callback_url": nil}
	default:
		return nil
	}
	return out
}

// SendSMS does not pass the delivery callback URL to Bird. Bird signs a per-message URL with a
// workspace secret that nobody can read before rotating it, not with an endpoint's secret, and sends
// opt-outs to endpoints only. The customer registers the URL as an endpoint instead.
// https://bird.com/docs/guides/sms/callbacks
func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	credentials := req.GetAccount().GetCredentials().GetValues()
	region, key := credentials["region"], credentials["apiKey"]
	send := message(req.GetSettings())
	if !validKey(region, key) || req.GetAccount().GetSettingsVersion() != 1 || send == nil ||
		!phone.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	send["to"], send["text"] = req.GetTo(), req.GetBody()
	var accepted struct {
		ID string `json:"id"`
	}
	answer, err := a.call(ctx, region, key, http.MethodPost, "sms/messages", send, &accepted)
	if err != nil {
		return nil, err
	}
	if answer.Issue == nil && answer.Status == http.StatusAccepted && messageID.MatchString(accepted.ID) {
		return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: accepted.ID}, nil
	}
	failure, code := answer.Failure(), errorCode(answer.Body)
	switch {
	case answer.Refused():
	// A 409 for a request still in progress, or one that says nothing, does not settle whether the message
	// is accepted. Any other does. https://bird.com/docs/guides/sms/delivery-errors
	case answer.Status == http.StatusConflict && code != requestInProgress && code != 0:
		failure = exchange.Failure{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED}
	default:
		code = 0
	}
	if kind, ok := refusalKind(answer.Status, code); ok {
		failure = failure.As(kind)
	}
	return &v1.SendSMSResponse{
		Outcome: failure.Outcome, Diagnostic: failure.Diagnostic, FailureKind: failure.Kind,
		ErrorCode: int32(code), RetryAfter: failure.RetryAfter,
	}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

// errorCode is the number of Bird's error code without its E, zero when the body gave none.
func errorCode(body []byte) int {
	var refusal struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &refusal) != nil {
		return 0
	}
	digits, ok := strings.CutPrefix(refusal.Error.Code, "E")
	n, err := strconv.ParseInt(digits, 10, 32)
	if !ok || err != nil || n < 0 {
		return 0
	}
	return int(n)
}

// refusalKind classifies a refused send by Bird's error code, or by 421, and tells whether either
// says more than the status does.
// https://bird.com/docs/api/errors
func refusalKind(status, code int) (v1.FailureKind, bool) {
	switch code {
	case 12077, 25000, 25001:
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT, true
	// The country or the number of this recipient, which another recipient does not share. A sender
	// not registered for that country is one of them: it still sends elsewhere.
	case 12003, 12014, 12015, 12016, 12018, 12020, 12021, 12023, 12087, 12093:
		return v1.FailureKind_FAILURE_KIND_DESTINATION, true
	case 12001:
		return v1.FailureKind_FAILURE_KIND_CONTENT, true
	case 2001, 2035, 2084, 2102, 2103,
		12017, 12056, 12088, 12127, 12128, 12138, 12139:
		return v1.FailureKind_FAILURE_KIND_PERMISSION, true
	// 12111 is the daily spend limit of one country.
	case 3000, 7001, 7012, 12111:
		return v1.FailureKind_FAILURE_KIND_QUOTA, true
	// No rate for what was asked: a 402 that does not say the wallet is empty.
	case 7003:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED, true
	}
	if status == http.StatusMisdirectedRequest {
		return v1.FailureKind_FAILURE_KIND_VALIDATION, true
	}
	return v1.FailureKind_FAILURE_KIND_UNSPECIFIED, false
}
