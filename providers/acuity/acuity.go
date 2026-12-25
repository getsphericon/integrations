// Package acuity receives the appointments of an Acuity Scheduling account through webhooks it creates,
// and imports the appointments it holds.
package acuity

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

//go:embed acuity.png
var logo string

const (
	ID              = "acuity"
	SettingsVersion = 1

	appointmentsTopic  = "appointments"
	appointmentsStream = "appointments"
	userSetting        = "userId"
	keySetting         = "apiKey"
	signingSetting     = "signingKey"

	apiOrigin       = "https://acuityscheduling.com/api/v1"
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Acuity Scheduling response")
	signature   = webhookhmac.Scheme{SignatureHeader: "X-Acuity-Signature", Encoding: webhookhmac.Base64}
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Acuity Scheduling", SettingsVersion: SettingsVersion,
		SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryScheduling()},
		RequestHeaders:       signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingKey":{"type":"string","title":"Webhook signing key","description":"Turning on the Appointments subscription saves the API key that Acuity signs its webhooks with. Leave this empty.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: appointmentsTopic, DisplayName: "Appointments"}},
			ImportStreams: []*v1.ImportStream{{
				Id: appointmentsStream, DisplayName: "Appointments", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
			}},
		},
		Description:      "React when a meeting is booked, rescheduled, canceled or missed in Acuity Scheduling, and import the appointments.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/acuity",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy your API credentials", Body: "In Acuity Scheduling, open Integrations, API, and copy the numeric User ID and the API Key. Acuity offers the API on some of its plans only."},
			{Title: "Receive appointments", Body: "Turn on the Appointments subscription. It creates three webhooks in your account, and turning it off removes them. Acuity signs them with your API key, so turn the subscription on again after you reset the key. A booking records no marketing consent. Intake forms and notes are not read."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["userId","apiKey"],"properties":{"userId":{"type":"string","title":"User ID","description":"The numeric User ID shown beside the API key.","pattern":"^[0-9]{1,19}$"},"apiKey":{"type":"string","title":"API key","description":"Copy it in Acuity Scheduling under Integrations, API.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

type credentials struct{ user, key string }

func credentialsOf(values map[string]string) (credentials, bool) {
	c := credentials{values[userSetting], values[keySetting]}
	return c, c.user != "" && c.key != ""
}

func issueOf(status int) v1.CheckIssue {
	switch {
	case status >= 200 && status < 300:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case status == http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	// Acuity answers 400 when the account holds its 25 webhooks already.
	case status == http.StatusBadRequest, status == http.StatusNotFound:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case status == http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// call sends one request and decodes a successful answer into output. status is 0 when Acuity gave
// none. A refusal's text can repeat the request, so it is not read.
func (a *Adapter) call(ctx context.Context, c credentials, method, path string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiOrigin+path, body)
	if err != nil {
		return 0, errResponse
	}
	req.SetBasicAuth(c.user, c.key)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || output == nil {
		return resp.StatusCode, nil
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output) != nil {
		// What is not JSON is no answer of the API's.
		return 0, nil
	}
	return resp.StatusCode, nil
}

// account is the id of the user the credentials read, which stays the same when the key is reset.
func (a *Adapter) account(ctx context.Context, c credentials) (string, v1.CheckIssue, error) {
	var me struct{ ID int64 }
	status, err := a.call(ctx, c, http.MethodGet, "/me", nil, &me)
	if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return "", issueOf(status), err
	}
	if me.ID <= 0 {
		return "", 0, errResponse
	}
	return strconv.FormatInt(me.ID, 10), v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// bound reads the credentials and holds them to the account the Connection is bound to.
func (a *Adapter) bound(ctx context.Context, values map[string]string, accountID string) (credentials, v1.CheckIssue, error) {
	c, ok := credentialsOf(values)
	if !ok {
		return c, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	id, issue, err := a.account(ctx, c)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && id != accountID {
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return c, issue, err
}

func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	c, ok := credentialsOf(req.GetCredentials())
	if !ok {
		return refused(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	id, issue, err := a.account(ctx, c)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(resource, path string) *v1.ResourceAccess {
		status, err := a.call(ctx, c, http.MethodGet, path, nil, nil)
		issue := issueOf(status)
		if err != nil {
			issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		}
		return &v1.ResourceAccess{Id: resource, Availability: access(issue), Issue: issue}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		SubscriptionTopics: []*v1.ResourceAccess{probe(appointmentsTopic, "/webhooks")},
		ImportStreams:      []*v1.ResourceAccess{probe(appointmentsStream, "/appointments?max=1&excludeForms=true")},
	}, nil
}

func access(issue v1.CheckIssue) v1.CheckState {
	switch issue {
	case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.CheckIssue_CHECK_ISSUE_THROTTLED, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}
