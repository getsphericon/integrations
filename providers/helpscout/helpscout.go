// Package helpscout imports the customers of a Help Scout account and receives the changes of its
// conversations through a webhook it creates.
package helpscout

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed helpscout.png
var logo string

const (
	ID              = "help-scout"
	SettingsVersion = 1

	customersStream  = "customers"
	appIDSetting     = "appId"
	appSecretSetting = "appSecret"
	signingSetting   = "signingSecret"

	origin          = "https://api.helpscout.net"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid Help Scout response")

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The app secret and the token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Help Scout", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategorySupport()},
		RequestHeaders: append(signature.RequestHeaders(), eventHeader),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingSecret":{"type":"string","title":"Webhook signing secret","description":"Turning on the Conversations subscription creates the webhook in Help Scout and saves its secret. Leave this empty.","minLength":1,"maxLength":40,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: conversationsTopic, DisplayName: "Conversations"}},
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the customers of a Help Scout account and react when their conversations are opened or closed.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/help-scout",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an app", Body: "In Help Scout, open Your Profile, My apps and choose Create My App. The form asks for a redirection URL, which is not used here: enter any address of yours. Copy the App ID and the App Secret. The app acts as you, so your user needs the permission to access the contacts and companies directory, and the right to manage apps for the conversation events."},
			{Title: "Choose what to import", Body: "Customers with an email address or a phone number are imported. An imported person receives no marketing email without a recorded consent."},
			{Title: "Receive conversation events", Body: "Turn on the Conversations subscription. It creates a webhook of the convo.created and convo.status events for all inboxes, and turning it off removes that webhook."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["appId","appSecret"],"properties":{` +
			`"appId":{"type":"string","title":"App ID","description":"The App ID of your own app, in Help Scout under Your Profile, My apps.","minLength":1,"maxLength":256},` +
			`"appSecret":{"type":"string","title":"App Secret","description":"The App Secret of the same app.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// authorize exchanges the app's secret for a token by the client credentials grant.
func (a *Adapter) authorize(ctx context.Context, credentials map[string]string) (string, v1.CheckIssue, error) {
	id, secret := credentials[appIDSetting], credentials[appSecretSetting]
	if id == "" || secret == "" {
		return "", v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	var answer struct {
		Token string `json:"access_token"`
	}
	status, err := a.send(ctx, "", http.MethodPost, "/v2/oauth2/token", map[string]string{
		"grant_type": "client_credentials", "client_id": id, "client_secret": secret,
	}, &answer)
	switch {
	case err != nil:
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, err
	// A refusal of the grant is one of the app's id or secret.
	case status == http.StatusBadRequest:
		return "", v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status != http.StatusOK:
		return "", statusIssue(status), nil
	case answer.Token == "":
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	return answer.Token, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// send sends one request and decodes a 200 answer into output. status is 0 when Help Scout gave none.
func (a *Adapter) send(ctx context.Context, token, method, path string, input, output any) (status int, err error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return 0, errResponse
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && output != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return resp.StatusCode, errResponse
		}
	}
	return resp.StatusCode, nil
}

// statusIssue reads the status of a request that was not answered as expected, or 200.
func statusIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusOK:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// CheckConnection names the account by the company id of the app's owner, which stays the same when
// the app is replaced, and reads the customers to see that the owner may.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	var me struct {
		CompanyID int64 `json:"companyId"`
	}
	status, err := a.send(ctx, token, http.MethodGet, "/v2/users/me", nil, &me)
	if err != nil {
		return nil, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	if me.CompanyID <= 0 {
		return nil, errResponse
	}
	status, err = a.send(ctx, token, http.MethodGet, "/v3/customers", nil, nil)
	if err != nil {
		return nil, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	// Access is proven by now, so a failure of this request is the topic's alone: issue says which.
	topic := &v1.ResourceAccess{Id: conversationsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	part, cancel := partOf(ctx)
	defer cancel()
	status, err = a.send(part, token, http.MethodGet, "/v2/webhooks", nil, nil)
	issue = statusIssue(status)
	if err != nil {
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		topic.Availability, topic.Issue = unavailable(issue).GetAccess(), issue
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: strconv.FormatInt(me.CompanyID, 10),
		SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}

// partOf gives a request half of the time that is left, so that the answer can still be sent when
// the request gets none.
func partOf(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/2)
}

func unavailable(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
