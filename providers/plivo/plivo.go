// Package plivo implements Plivo SMS sending and delivery callbacks.
package plivo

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

//go:embed plivo.png
var plivoLogo string

const ID = "plivo"

//go:embed schema/account.json
var accountSchema string

//go:embed schema/sms-send.json
var smsSchema string

var (
	authID    = regexp.MustCompile(`^[A-Z0-9]{20}$`)
	sender    = regexp.MustCompile(`^(\+?[1-9][0-9]{6,13}|[A-Za-z0-9]{1,11})$`)
	number    = regexp.MustCompile(`^\+?[1-9][0-9]{6,13}$`)
	messageID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type Adapter struct {
	client   http.Client
	endpoint string
}

// New uses Plivo's API unless a fixture endpoint is supplied.
func New(client *http.Client, endpoint string) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if endpoint == "" {
		endpoint = "https://api.plivo.com"
	}
	return &Adapter{client: c, endpoint: strings.TrimRight(endpoint, "/")}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(plivoLogo),
		ProviderId: ID, DisplayName: "Plivo", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send SMS and receive delivery reports from your Plivo account.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/plivo",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategorySMS()},
		RequestHeaders:       []string{signatureHeader, nonceHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		AccountSchemaJson:    accountSchema,
		UseSchemasJson:       map[string]string{v1.Capability_CAPABILITY_SMS_SEND.String(): smsSchema},
	}
}

func validCredentials(credentials map[string]string) bool {
	token := credentials["authToken"]
	return authID.MatchString(credentials["authId"]) && token != "" && len(token) <= 4096
}

func (a *Adapter) request(ctx context.Context, credentials map[string]string, method, path string, payload []byte, result any) (int, error) {
	endpoint := a.endpoint + "/v1/Account/" + credentials["authId"] + "/" + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(credentials["authId"], credentials["authToken"])
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		// The body is read-only; a failed Close loses nothing.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= http.StatusBadRequest {
		return resp.StatusCode, nil
	}
	const maxResponse = 512 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return resp.StatusCode, errors.New("cannot read provider response")
	}
	if err := json.Unmarshal(body, result); err != nil {
		return resp.StatusCode, errors.New("cannot decode provider response")
	}
	return resp.StatusCode, nil
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	credentials := req.GetCredentials()
	from := req.GetSettings()["from"]
	if !validCredentials(credentials) || req.GetSettingsVersion() != 1 ||
		!sender.MatchString(from) || !number.MatchString(req.GetTo()) || req.GetBody() == "" {
		return &v1.SendSMSResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_REFUSED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, FailureKind: v1.FailureKind_FAILURE_KIND_VALIDATION,
		}, nil
	}
	data := map[string]string{"src": from, "dst": req.GetTo(), "text": req.GetBody()}
	if callback := req.GetDeliveryCallbackUrl(); callback != "" {
		data["url"] = callback
		data["method"] = http.MethodPost
	}
	payload, _ := json.Marshal(data)
	var response struct {
		IDs []string `json:"message_uuid"`
	}
	status, err := a.request(ctx, credentials, http.MethodPost, "Message/", payload, &response)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		return &v1.SendSMSResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_REFUSED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, FailureKind: refusalKind(status),
		}, nil
	}
	if err != nil || status != http.StatusAccepted || len(response.IDs) != 1 || !messageID.MatchString(response.IDs[0]) {
		return &v1.SendSMSResponse{
			Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}, nil
	}
	return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: response.IDs[0]}, nil
}

func refusalKind(status int) v1.FailureKind {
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
