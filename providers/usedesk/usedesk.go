// Package usedesk imports the clients of a Usedesk account and receives the openings and closings of
// its tickets.
package usedesk

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed usedesk.png
var logo string

const (
	ID              = "usedesk"
	SettingsVersion = 1

	clientsStream      = "clients"
	tokenSetting       = "apiToken"
	applicationSetting = "applicationId"

	origin = "https://api.usedesk.ru"
)

var errResponse = errors.New("invalid Usedesk response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Usedesk", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategorySupport()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"applicationId":{"type":"string","title":"Application ID","description":"The ID приложения of the API channel. Usedesk sends it with every ticket event, and each one is checked against it. Some accounts send the secret key in its place: enter that one if the events are refused.","minLength":1,"maxLength":128,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: clientsStream, DisplayName: "Clients", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			}},
		},
		Description:      "Import the clients of a Usedesk account and react when their tickets are opened or closed.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/usedesk",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API channel", Body: "In Usedesk, open Каналы, Добавить канал, API and give the channel a name. Leave Redirect URL empty for now and save. Copy the secret key (секретный ключ) the channel then shows. Only accounts in the Usedesk cloud can be connected, not a self-hosted one."},
			{Title: "Choose what to import", Body: "Clients with an email address or a phone number are imported. Usedesk records no marketing consent, so an imported person receives no marketing email. It does not tell which clients changed: run the import again to get later changes."},
			{Title: "Receive ticket events", Body: "Copy the ID приложения of the API channel into the field here. Some accounts send the secret key in its place: enter that one if the events are refused. Then open the channel in Usedesk, enter the address shown here as Redirect URL and turn on JSON запрос. Choose the channels to follow, and under Отслеживание запросов turn on the events of a new ticket and of a changed ticket. Save the channel."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiToken"],"properties":{"apiToken":{"type":"string","title":"Secret key","description":"The secret key of an API channel, in Usedesk under Каналы.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

// Usedesk answers a refusal with the status 200 and one of these codes in the body.
const (
	invalidToken  = 112
	unknownTicket = 113
	accessError   = 115
	unknownClient = 119
	requestLimits = 121
)

// refusal is the code of an answer that refuses, zero for any other answer.
func refusal(answer exchange.Answer) int {
	var said struct{ Code int }
	// A list, or a body of another shape, names no code.
	_ = json.Unmarshal(answer.Body, &said)
	return said.Code
}

func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status < 200 || answer.Status >= 300 {
		return nil
	}
	switch refusal(answer) {
	case 0:
		return nil
	case invalidToken:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case accessError:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case requestLimits:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case unknownTicket, unknownClient:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// call runs one method of the API. The token goes in the form, as Usedesk asks, and never in the address.
func (a *Adapter) call(ctx context.Context, credentials map[string]string, method string, form map[string]string, output any) (exchange.Answer, error) {
	token := credentials[tokenSetting]
	if token == "" {
		return exchange.Answer{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	request := a.service.Request(ctx).SetFormData(form).SetFormData(map[string]string{"api_token": token})
	return a.service.Do(request, http.MethodPost, origin+"/"+method, output)
}

// idOf is an id that Usedesk writes as a number, and in places as a string. It is empty for none.
func idOf(id json.Number) string {
	value, err := id.Int64()
	if err != nil || value <= 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

// clock reads a time of the API, which is in UTC and says no zone.
func clock(value string) (time.Time, bool) {
	at, err := time.Parse(time.DateTime, value)
	return at, err == nil
}

// CheckConnection reads the clients, and names the account by the company id. No method tells whose the
// token is, so the id is that of a client, and of a group in an account that has no clients yet.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	var listed []listedClient
	answer, err := a.call(ctx, req.GetCredentials(), "clients", map[string]string{"offset": "0"}, &listed)
	if err != nil || answer.Issue != nil {
		return unavailable(answer.Issue), err
	}
	var company string
	if len(listed) > 0 {
		id := idOf(listed[0].ID)
		if id == "" {
			return nil, errResponse
		}
		var found client
		if found, answer, err = a.client(ctx, req.GetCredentials(), id); err != nil || answer.Issue != nil {
			return unavailable(answer.Issue), err
		}
		if company = idOf(found.CompanyID); company == "" {
			return nil, errResponse
		}
	} else {
		var groups []struct {
			CompanyID json.Number `json:"company_id"`
		}
		if answer, err = a.call(ctx, req.GetCredentials(), "groups", nil, &groups); err != nil || answer.Issue != nil {
			return unavailable(answer.Issue), err
		}
		if len(groups) == 0 {
			return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
		}
		if company = idOf(groups[0].CompanyID); company == "" {
			return nil, errResponse
		}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: company,
		ImportStreams: []*v1.ResourceAccess{{Id: clientsStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
	}, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
