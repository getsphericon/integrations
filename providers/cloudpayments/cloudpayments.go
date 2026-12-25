// Package cloudpayments receives the payments, refunds and subscriptions a CloudPayments site
// notifies of, and imports its past payments.
package cloudpayments

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

//go:embed cloudpayments.png
var logo string

const (
	ID              = "cloudpayments"
	SettingsVersion = 1

	paymentsStream  = "payments"
	paymentsTopic   = "payments"
	publicIDSetting = "publicId"
	secretSetting   = "apiSecret"

	baseURL         = "https://api.cloudpayments.ru"
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid CloudPayments response")
	publicID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "CloudPayments", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryPayments()},
		RequestHeaders: []string{signatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"apiSecret":{"type":"string","title":"API Secret","description":"Turning on the payments and subscriptions events sets the notification addresses in CloudPayments and saves the secret. Leave this empty unless you enter the addresses yourself.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: paymentsTopic, DisplayName: "Payments and subscriptions"}},
			ImportStreams: []*v1.ImportStream{{
				Id: paymentsStream, DisplayName: "Payments", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"manual", "all"},
				LiveTopicId: paymentsTopic,
			}},
		},
		Description:      "Record the payments and refunds of a CloudPayments site as orders, and react when payments fail and subscriptions start or end.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/cloudpayments",
		SetupSections: []*v1.SetupSection{
			{Title: "Check your other sources", Body: "Connect CloudPayments only if no connected store already reports the same orders, or their revenue is counted twice."},
			{Title: "Copy the keys", Body: "In the CloudPayments account, open your site's settings and copy its Public ID and API Secret."},
			{Title: "Pass the email address", Body: "Payments are matched to people by email. Pass the payer's email address with each payment: a payment without one is not recorded."},
			{Title: "Receive events", Body: "Turn on Payments and subscriptions. The Pay, Fail, Confirm, Refund and Recurrent notification addresses of the site are set for you. A site holds one address for each: if your shop or another system uses any of these notifications, leave them as they are and do not turn on events. You can still import payments."},
			{Title: "Import past payments", Body: "Import the payments made before events were turned on."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["publicId","apiSecret"],"properties":{"publicId":{"type":"string","title":"Public ID","description":"The Public ID of your site, shown in its settings in CloudPayments.","pattern":"^[A-Za-z0-9_-]{1,128}$"},"apiSecret":{"type":"string","title":"API Secret","description":"The API Secret shown next to the Public ID in the site's settings.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
	}
}

type site struct{ publicID, secret string }

func siteOf(credentials map[string]string) (site, bool) {
	s := site{credentials[publicIDSetting], credentials[secretSetting]}
	return s, publicID.MatchString(s.publicID) && s.secret != ""
}

// answer is the envelope every method of the API answers in.
type answer struct {
	Success bool
	Message string
	Model   json.RawMessage
}

// call posts input to a method of the API. status is 0 when CloudPayments gave none.
func (a *Adapter) call(ctx context.Context, s site, path string, input any) (out answer, status int, err error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return out, 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, body)
	if err != nil {
		return out, 0, errResponse
	}
	req.SetBasicAuth(s.publicID, s.secret)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return out, 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&out); err != nil {
			return out, resp.StatusCode, errResponse
		}
	}
	return out, resp.StatusCode, nil
}

// CheckConnection names the account by the Public ID of the site.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := siteOf(req.GetCredentials())
	if !ok {
		return billing.Unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	tested, status, err := a.call(ctx, s, "/test", nil)
	if err != nil {
		return nil, err
	}
	if issue := billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return billing.Unavailable(issue), nil
	}
	if !tested.Success {
		return billing.Unavailable(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE), nil
	}
	topic := &v1.ResourceAccess{Id: paymentsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	_, issue, err := a.notification(ctx, s, notificationTypes[0])
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		topic.Availability, topic.Issue = billing.Unavailable(issue).GetAccess(), issue
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.publicID, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}
