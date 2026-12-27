// Package helpscout imports the customers of a Help Scout account and receives the changes of its
// conversations through a webhook it creates.
package helpscout

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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

	origin = "https://api.helpscout.net"
)

var errResponse = errors.New("invalid Help Scout response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter}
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
func (a *Adapter) authorize(ctx context.Context, credentials map[string]string) (string, *v1.Issue, error) {
	id, secret := credentials[appIDSetting], credentials[appSecretSetting]
	if id == "" || secret == "" {
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	var granted struct {
		Token string `json:"access_token" exchange:"required"`
	}
	answer, err := a.call(ctx, "", http.MethodPost, "/v2/oauth2/token", nil, map[string]string{
		"grant_type": "client_credentials", "client_id": id, "client_secret": secret,
	}, &granted)
	switch {
	case err != nil:
		return "", nil, err
	// A refusal of the grant is one of the app's id or secret.
	case answer.Status == http.StatusBadRequest:
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case answer.Issue != nil:
		return "", answer.Issue, nil
	}
	return granted.Token, nil, nil
}

// call sends one request, with the token when there is one, and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, token, method, path string, query url.Values, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(token).SetQueryParamsFromValues(query)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, origin+path, output)
}

// CheckConnection names the account by the company id of the app's owner, which stays the same when
// the app is replaced, and reads the customers to see that the owner may.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	var me struct {
		CompanyID int64 `json:"companyId" exchange:"required"`
	}
	answer, err := a.call(ctx, token, http.MethodGet, "/v2/users/me", nil, nil, &me)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return unavailable(answer.Issue), nil
	}
	if me.CompanyID <= 0 {
		return nil, errResponse
	}
	answer, err = a.call(ctx, token, http.MethodGet, "/v3/customers", nil, nil, new(customerPage))
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return unavailable(answer.Issue), nil
	}
	// Access is proven by now, so a failure of this request is the topic's alone: issue says which.
	topic := &v1.ResourceAccess{Id: conversationsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	part, cancel := partOf(ctx)
	defer cancel()
	answer, err = a.call(part, token, http.MethodGet, "/v2/webhooks", nil, nil, new(webhookPage))
	issue = answer.Issue
	if err != nil {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	if issue != nil {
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

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
