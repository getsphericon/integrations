// Package sinch implements SMS sending, delivery reports, replies and opt-outs over Sinch's
// Conversation API.
package sinch

import (
	"bytes"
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

//go:embed sinch.png
var logo []byte

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

const (
	ID            = "sinch"
	tokenEndpoint = "https://auth.sinch.com/oauth2/token"
	channel       = "SMS"
)

var (
	// identifier is what a project or an app is named with, and is safe as a segment of a path.
	identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// A colon would end the user name of the token request.
	keyID     = regexp.MustCompile(`^[\x21-\x39\x3b-\x7e]{1,256}$`)
	secret    = regexp.MustCompile(`^[\x21-\x7e]+$`)
	sender    = regexp.MustCompile(`^(\+?[0-9]{3,15}|[A-Za-z0-9 ]{1,11})$`)
	digits    = regexp.MustCompile(`^\+?[0-9]+$`)
	phone     = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	messageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

type Adapter struct {
	client http.Client
}

// New creates an adapter for Sinch's Conversation API.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	// The key and the token must never be forwarded to a redirect destination.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: c}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    logo,
		ProviderId: ID, DisplayName: "Sinch", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports, replies and opt-outs from your Sinch Conversation API app.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/sinch",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:       []string{signatureHeader, nonceHeader, timestampHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
		SetupSections: []*v1.SetupSection{
			{Title: "Prepare the app", Body: "In the Sinch dashboard, under Conversation API, create an app or open one, note its region and ID, and set up its SMS channel with your number or sender ID."},
			{Title: "Create an access key", Body: "Under Settings, Access keys, copy the project ID and create an access key. Its secret is shown once."},
			{Title: "Add the webhook", Body: "In the app, add a webhook with the callback URL of the sender as its target, a secret of your choice, and exactly the triggers MESSAGE_DELIVERY, MESSAGE_INBOUND and OPT_OUT. Enter the same secret here. Without this webhook no delivery report, reply or opt-out arrives."},
			{Title: "Turn on opt-outs", Body: "Sinch reports opt-outs by keyword only when consent management is enabled on the app."},
		},
	}
}

// account is one Conversation API app and the key that acts for it.
type account struct{ origin, project, app, keyID, keySecret string }

func accountOf(credentials map[string]string) (account, bool) {
	a := account{
		project: credentials["projectId"], app: credentials["appId"],
		keyID: credentials["keyId"], keySecret: credentials["keySecret"],
	}
	switch region := credentials["region"]; region {
	case "us", "eu", "br":
		a.origin = "https://" + region + ".conversation.api.sinch.com"
	default:
		return account{}, false
	}
	return a, identifier.MatchString(a.project) && identifier.MatchString(a.app) &&
		keyID.MatchString(a.keyID) && validSecret(a.keySecret)
}

// validSecret tells whether a secret or a token can be sent in a header.
func validSecret(value string) bool {
	return len(value) <= 4096 && secret.MatchString(value)
}

// do sends the request. status is zero when Sinch gave no answer.
func (a *Adapter) do(req *http.Request) (int, []byte, error) {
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

// token exchanges the access key for a short-lived token by the client credentials grant. status is
// http.StatusOK only when a token came.
// https://developers.sinch.com/docs/identity-access-management/authenticate/oauth2
func (a *Adapter) token(ctx context.Context, account account) (string, int) {
	form := url.Values{"grant_type": {"client_credentials"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form))
	if err != nil {
		return "", 0
	}
	req.SetBasicAuth(account.keyID, account.keySecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, body, err := a.do(req)
	if status != http.StatusOK {
		return "", status
	}
	var answer struct {
		Token string `json:"access_token"`
	}
	if err != nil || json.Unmarshal(body, &answer) != nil || !validSecret(answer.Token) {
		return "", 0
	}
	return answer.Token, status
}

// call calls the Conversation API with the token.
func (a *Adapter) call(ctx context.Context, token, method, address string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return a.do(req)
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	account, ok := accountOf(req.GetCredentials())
	from := req.GetSettings()["from"]
	if !ok || req.GetSettingsVersion() != 1 || !sender.MatchString(from) ||
		!phone.MatchString(req.GetTo()) || req.GetBody() == "" {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	token, status := a.token(ctx, account)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status != http.StatusOK {
		return tokenRefusal(status), nil
	}
	// The request's delivery_callback_url is left out: Sinch signs a callback to a message's own
	// callback_url with another secret of the app, which only its API can set. The app's one webhook
	// carries the delivery reports.
	// https://developers.sinch.com/docs/conversation/callbacks
	payload, _ := json.Marshal(map[string]any{
		"app_id": account.app,
		"recipient": map[string]any{"identified_by": map[string]any{"channel_identities": []map[string]string{
			// The send examples of Sinch's SDKs write the number in E.164 with the plus sign, though
			// its callbacks leave it out. https://github.com/sinch/sinch-sdk-java (Send.java)
			{"channel": channel, "identity": req.GetTo()},
		}}},
		"message":                map[string]any{"text_message": map[string]string{"text": req.GetBody()}},
		"channel_priority_order": []string{channel},
		// https://developers.sinch.com/docs/conversation/channel-support/sms/properties
		"channel_properties": map[string]string{"SMS_SENDER": from},
	})
	status, body, err := a.call(ctx, token, http.MethodPost,
		account.origin+"/v1/projects/"+account.project+"/messages:send", payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A refusal names no code beyond the status, so nothing tells a recipient apart from the rest.
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		kind := refusalKind(status)
		return refused(diagnostic(kind), kind), nil
	}
	var accepted struct {
		MessageID string `json:"message_id"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &accepted) != nil || !messageID.MatchString(accepted.MessageID) {
		return &v1.SendSMSResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}, nil
	}
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: accepted.MessageID}, nil
}

func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendSMSResponse {
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

// tokenRefusal answers a send that got no token. The message endpoint was never reached, so the
// refusal is definite whatever happened.
func tokenRefusal(status int) *v1.SendSMSResponse {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized:
		return refused(v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	case http.StatusForbidden:
		return refused(v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION)
	case http.StatusTooManyRequests:
		return refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED)
	default:
		return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
	}
}

func refusalKind(status int) v1.FailureKind {
	switch status {
	case http.StatusBadRequest:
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
