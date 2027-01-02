// Package bitrix24 imports the contacts of a Bitrix24 cloud account and receives the changes of its
// deals.
package bitrix24

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed bitrix24.png
var logo string

const (
	ID              = "bitrix24"
	SettingsVersion = 1

	contactsStream = "contacts"
	webhookSetting = "webhookUrl"
	tokenSetting   = "applicationToken"
)

var (
	errResponse = errors.New("invalid Bitrix24 response")

	// webhookAddress is an inbound webhook of a cloud account. Its path is the credential, so no host
	// outside Bitrix24's own domains is taken.
	webhookAddress = regexp.MustCompile(`^https://([a-z0-9][a-z0-9-]{0,62}\.bitrix24\.(?:ru|by|kz|com|eu|de|fr|pl|es|com\.br|cn|com\.tr|in|vn|jp|id|it|co|mx|uk|ae))/rest/([0-9]{1,19})/([A-Za-z0-9]{8,64})/?$`)
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	// An account that was renamed or moved answers from another address.
	adapter := &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Bitrix24", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			WonDeals: true,
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"applicationToken":{"type":"string","title":"Application token","description":"The token Bitrix24 shows after you save the outbound webhook. Every deal event is checked against it.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the contacts of a Bitrix24 account and react when its deals are created, change stage, or are won or lost.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/bitrix24",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an inbound webhook", Body: "In Bitrix24, open Developer resources, Other, Inbound webhook. Give it the CRM (crm) permission and copy the address up to and including the code, such as https://example.bitrix24.com/rest/1/code/. The webhook sees what its user sees, so create it as a user who can read every contact and deal. The account needs a plan that includes the REST API. Only cloud accounts on a bitrix24 domain can be connected."},
			{Title: "Choose what to import", Body: "Open the account's contacts and choose the fields to import. Bitrix24 records no marketing consent, so a contact is imported and receives no marketing email."},
			{Title: "Receive deal events", Body: "In Developer resources, Other, add an Outbound webhook with the address shown here and the events ONCRMDEALADD and ONCRMDEALUPDATE. Save it and copy its application token into the field here. An event is about the deal's primary contact, who needs an email address. A move to another pipeline from the deal form is not reported."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookUrl"],"properties":{"webhookUrl":{"type":"string","title":"Inbound webhook address","description":"The address of an inbound webhook with the crm permission, such as https://example.bitrix24.com/rest/1/code/. Create it under Developer resources.","maxLength":255,"writeOnly":true}}}`,
	}
}

// account is an inbound webhook. Its address carries the secret, so it goes into no error.
type account struct{ host, base string }

func accountOf(credentials map[string]string) (account, bool) {
	address, err := url.Parse(strings.TrimSpace(credentials[webhookSetting]))
	if err != nil {
		return account{}, false
	}
	// The host is read without regard to case, the code of the webhook is not.
	address.Host = strings.ToLower(address.Host)
	parts := webhookAddress.FindStringSubmatch(address.String())
	if parts == nil {
		return account{}, false
	}
	return account{host: parts[1], base: "https://" + parts[1] + "/rest/" + parts[2] + "/" + parts[3] + "/"}, true
}

// envelope is the body around the result of a method and around its refusal.
type envelope struct {
	Result      json.RawMessage `exchange:"required"`
	Error       json.RawMessage
	Description string `json:"error_description"`
}

func (e envelope) code() string {
	var code string
	_ = json.Unmarshal(e.Error, &code)
	return code
}

// explain reads the error code and its text.
func explain(answer exchange.Answer) *v1.Issue {
	var said envelope
	// A body of another shape names no error.
	_ = json.Unmarshal(answer.Body, &said)
	switch said.code() {
	case "QUERY_LIMIT_EXCEEDED", "OPERATION_TIME_LIMIT":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case "INVALID_CREDENTIALS", "NO_AUTH_FOUND", "expired_token":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case "insufficient_scope", "user_access_error":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	// The account's plan or settings give no REST API, its use of it is blocked, or the webhook lacks
	// the crm permission.
	case "ACCESS_DENIED", "FEATURE_NOT_AVAILABLE_ON_CURRENT_PLAN", "ERROR_METHOD_NOT_FOUND", "OVERLOAD_LIMIT":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	switch status := answer.Status; {
	case status == http.StatusUnauthorized, status == http.StatusTooManyRequests:
	// A method refuses its user's rights with an empty code and this text.
	case strings.Contains(said.Description, "Access denied"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status >= 200 && status < 300 && said.Error != nil:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	return nil
}

// call runs one method of the REST API and decodes the result of a successful one into output. A null is
// no result: an empty list is there. The webhook's address carries the secret, and no error names it.
func (a *Adapter) call(ctx context.Context, acc account, method string, input, output any) (exchange.Answer, error) {
	var reply envelope
	answer, err := a.service.Do(a.service.Request(ctx).SetBody(input), http.MethodPost, acc.base+method+".json", &reply)
	if err == nil && answer.Issue == nil && (string(reply.Result) == "null" || json.Unmarshal(reply.Result, output) != nil) {
		return answer, errResponse
	}
	return answer, err
}

// CheckConnection names the account by its host and reads one contact and the stage history of deals with the webhook.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	acc, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var found []json.RawMessage
	said, err := a.call(ctx, acc, "crm.contact.list", map[string]any{"select": []string{"ID"}, "start": -1}, &found)
	if err != nil {
		return nil, err
	}
	switch said.Issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		var history struct{}
		told, err := a.call(ctx, acc, "crm.stagehistory.list", map[string]any{"entityTypeId": 2, "select": []string{"ID"}}, &history)
		if err != nil {
			return nil, err
		}
		won := v1.CheckState_CHECK_STATE_AVAILABLE
		switch {
		case passing(told):
			won = v1.CheckState_CHECK_STATE_UNKNOWN
		case told.Issue != nil:
			won = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return &v1.CheckConnectionResponse{
			Permissions: []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_WON_DEALS_READ, Availability: won}},
			Access:      v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: acc.host,
			ImportStreams: []*v1.ResourceAccess{{Id: contactsStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
		}, nil
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: said.Issue}, nil
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: said.Issue}, nil
	}
}
