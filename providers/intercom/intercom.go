// Package intercom imports the contacts of an Intercom workspace and receives the changes of its
// conversations and tickets.
package intercom

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed intercom.png
var logo string

const (
	ID              = "intercom"
	SettingsVersion = 1

	contactsStream      = "contacts"
	tokenSetting        = "accessToken"
	regionSetting       = "region"
	clientSecretSetting = "clientSecret"

	apiVersion = "2.15"
)

// The API host of each region a workspace can be kept in.
var hosts = map[string]string{
	"us": "https://api.intercom.io",
	"eu": "https://api.eu.intercom.io",
	"au": "https://api.au.intercom.io",
}

var errResponse = errors.New("invalid Intercom response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Intercom", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategorySupport()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["clientSecret"],"properties":{"clientSecret":{"type":"string","title":"Client secret","description":"The client secret of your Intercom app, in the Developer Hub on the app's Basic information page. Intercom signs every notification with it.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Users and leads", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the users and leads of an Intercom workspace and react when their conversations and tickets are opened or closed.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/intercom",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an app and copy its token", Body: "In the Intercom Developer Hub, create an app for your own workspace. Give it the permissions Read and list users and companies, Read conversations and Read tickets. Copy the access token from Configure, Authentication, and choose the region your workspace is kept in."},
			{Title: "Choose what to import", Body: "Users and leads with an email address or a phone number are imported. A contact who unsubscribed from emails or marked one as spam is imported as unsubscribed, dated when it is imported. No one is imported as subscribed."},
			{Title: "Receive conversation and ticket events", Body: "In the Developer Hub, open Configure, Webhooks, enter the address shown here and subscribe to conversation.user.created, conversation.admin.closed, ticket.created and ticket.closed. Save the app's client secret here."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["region","accessToken"],"properties":{` +
			`"region":{"type":"string","title":"Region","description":"Where Intercom keeps your workspace's data.","oneOf":[{"const":"us","title":"United States"},{"const":"eu","title":"Europe"},{"const":"au","title":"Australia"}],"default":"us"},` +
			`"accessToken":{"type":"string","title":"Access token","description":"The access token of your own Intercom app, in the Developer Hub under Configure, Authentication.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request to the workspace's region and decodes a successful answer into output.
// status is 0 when Intercom gave none.
func (a *Adapter) call(ctx context.Context, credentials map[string]string, method, path string, input, output any) (int, *v1.Issue, error) {
	host, token := hosts[credentials[regionSetting]], credentials[tokenSetting]
	if host == "" || token == "" {
		return http.StatusUnauthorized, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	request := a.service.Request(ctx).SetAuthToken(token).SetHeader("Intercom-Version", apiVersion)
	if input != nil {
		request.SetBody(input)
	}
	answer, err := a.service.Do(request, method, host+path, output)
	return answer.Status, answer.Issue, err
}

// CheckConnection names the workspace by its id, which stays the same when the token is replaced, and
// reads one contact to see that the app may.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	var me struct {
		App struct {
			ID string `json:"id_code" exchange:"required"`
		}
	}
	_, issue, err := a.call(ctx, req.GetAccount().GetCredentials().GetValues(), http.MethodGet, "/me", nil, &me)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	var contacts struct {
		Data []struct{} `exchange:"required"`
	}
	_, issue, err = a.call(ctx, req.GetAccount().GetCredentials().GetValues(), http.MethodGet, "/contacts?per_page=1", nil, &contacts)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: me.App.ID}, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
