// Package pipedrive imports the people of a Pipedrive company and receives the changes of its deals.
package pipedrive

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed pipedrive.png
var logo string

const (
	ID              = "pipedrive"
	SettingsVersion = 1

	personsStream   = "persons"
	dealsTopic      = "deals"
	tokenSetting    = "apiToken"
	passwordSetting = "webhookPassword"

	baseURL = "https://api.pipedrive.com"
)

var errResponse = errors.New("invalid Pipedrive response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Pipedrive", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCRM()},
		RequestHeaders: []string{"Authorization"},
		DataSource: &v1.DataSourceDefinition{
			WonDeals: true,
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookPassword"],"properties":{"webhookPassword":{"type":"string","title":"Webhook password","description":"A long random value of your own. Pipedrive sends it with every deal event to prove where the event comes from.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: dealsTopic, DisplayName: "Deals"}},
			ImportStreams: []*v1.ImportStream{{
				Id: personsStream, DisplayName: "People", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the people of a Pipedrive company and react when their deals are created, change stage, or are won or lost.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/pipedrive",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the API token", Body: "In Pipedrive, open your account menu, Company settings, Personal preferences, API and copy your personal API token. The token sees what its user sees, so take it from a user who can see every person and deal."},
			{Title: "Choose what to import", Body: "Open the company's people and choose the fields to import. A person without a recorded consent is imported and receives no marketing email."},
			{Title: "Receive deal events", Body: "Set a webhook password and turn on Deals. The webhook is created in Pipedrive for you. An event is about the deal's contact person, who needs an email address."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiToken"],"properties":{"apiToken":{"type":"string","title":"API token","description":"The personal API token of a Pipedrive user. Find it in Pipedrive under Company settings, Personal preferences, API.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request with the user's token and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, token, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetHeader("X-Api-Token", token)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, baseURL+path, output)
}

// explain reads a refusal of Pipedrive's edge: it refuses a token that goes on after a 429 with a page
// of its own, not an answer of the API, which says nothing of what the token may read.
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status == http.StatusForbidden && !strings.HasPrefix(answer.Header.Get("Content-Type"), "application/json") {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	}
	return nil
}

// CheckConnection names the company by its id, which stays the same when the token is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token := req.GetAccount().GetCredentials().GetValues()[tokenSetting]
	if token == "" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var user struct {
		Data struct {
			CompanyID int64 `json:"company_id" exchange:"required"`
		}
	}
	answer, err := a.call(ctx, token, http.MethodGet, "/v1/users/me", nil, &user)
	if err != nil {
		return nil, err
	}
	switch issue := answer.Issue; issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: strconv.FormatInt(user.Data.CompanyID, 10),
	}, nil
}
