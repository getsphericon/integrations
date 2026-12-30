// Package plivo implements Plivo SMS sending and delivery callbacks.
package plivo

import (
	"context"
	_ "embed"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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
	service  *exchange.Service
	endpoint string
}

// New uses Plivo's API unless a fixture endpoint is supplied.
func New(client *http.Client, endpoint string) integrations.Provider {
	if endpoint == "" {
		endpoint = "https://api.plivo.com"
	}
	adapter := &Adapter{service: exchange.New(client), endpoint: strings.TrimRight(endpoint, "/")}
	return integrations.Provider{Manifest: adapter.Manifest(), SMS: adapter, Callbacks: adapter, Connection: adapter}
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

// call sends one request of the account and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, credentials map[string]string, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetBasicAuth(credentials["authId"], credentials["authToken"])
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, a.endpoint+"/v1/Account/"+credentials["authId"]+"/"+path, output)
}

func (a *Adapter) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	credentials := req.GetAccount().GetCredentials().GetValues()
	from := req.GetSettings()["from"]
	if !validCredentials(credentials) || req.GetAccount().GetSettingsVersion() != 1 ||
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
	var response struct {
		IDs []string `json:"message_uuid"`
	}
	answer, err := a.call(ctx, credentials, http.MethodPost, "Message/", data, &response)
	if err != nil {
		return nil, err
	}
	if answer.Issue == nil && answer.Status == http.StatusAccepted && len(response.IDs) == 1 && messageID.MatchString(response.IDs[0]) {
		return &v1.SendSMSResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: response.IDs[0]}, nil
	}
	failure := answer.Failure()
	return &v1.SendSMSResponse{
		Outcome: failure.Outcome, Diagnostic: failure.Diagnostic, FailureKind: failure.Kind, RetryAfter: failure.RetryAfter,
	}, nil
}
