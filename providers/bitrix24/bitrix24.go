// Package bitrix24 imports the contacts of a Bitrix24 cloud account and receives the changes of its
// deals.
package bitrix24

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
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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

	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Bitrix24 response")

	// webhookAddress is an inbound webhook of a cloud account. Its path is the credential, so no host
	// outside Bitrix24's own domains is taken.
	webhookAddress = regexp.MustCompile(`^https://([a-z0-9][a-z0-9-]{0,62}\.bitrix24\.(?:ru|by|kz|com|eu|de|fr|pl|es|com\.br|cn|com\.tr|in|vn|jp|id|it|co|mx|uk|ae))/rest/([0-9]{1,19})/([A-Za-z0-9]{8,64})/?$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret of the webhook's address must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Bitrix24", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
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
	address := strings.TrimSpace(credentials[webhookSetting])
	// The host is read without regard to case, the code of the webhook is not.
	if scheme, rest, found := strings.Cut(address, "://"); found {
		host, path, _ := strings.Cut(rest, "/")
		address = strings.ToLower(scheme+"://"+host) + "/" + path
	}
	parts := webhookAddress.FindStringSubmatch(address)
	if parts == nil {
		return account{}, false
	}
	return account{host: parts[1], base: "https://" + parts[1] + "/rest/" + parts[2] + "/" + parts[3] + "/"}, true
}

// answer is what Bitrix24 said. status is 0 when it gave none.
type answer struct {
	status      int
	code        string
	description string
	issue       *v1.Issue
}

func (a answer) ok() bool { return a.issue == nil }

// refusal reads the answer's status and error code.
func refusal(status int, failed bool, code, description string) *v1.Issue {
	switch code {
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
	switch {
	case status == http.StatusOK && !failed:
		return nil
	case status == http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	// An account that was renamed or moved answers from another address.
	case status >= 300 && status < 400:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case status == http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	// A method refuses its user's rights with an empty code and this text.
	case status == http.StatusForbidden, strings.Contains(description, "Access denied"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// call runs one method of the REST API and decodes the result of a successful one into output.
func (a *Adapter) call(ctx context.Context, acc account, method string, input, output any) (answer, error) {
	unavailable := answer{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	payload, err := json.Marshal(input)
	if err != nil {
		return unavailable, errResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, acc.base+method+".json", bytes.NewReader(payload))
	if err != nil {
		return unavailable, errResponse
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// The transport's error names the address, secret and all, so it is dropped.
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	var reply struct {
		Result      json.RawMessage
		Error       json.RawMessage
		Description string `json:"error_description"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&reply)
	var code string
	_ = json.Unmarshal(reply.Error, &code)
	said := answer{status: resp.StatusCode, code: code, description: reply.Description}
	said.issue = refusal(resp.StatusCode, reply.Error != nil, code, reply.Description)
	if said.ok() && (decodeErr != nil || json.Unmarshal(reply.Result, output) != nil) {
		return unavailable, errResponse
	}
	return said, nil
}

// CheckConnection names the account by its host and reads one contact with the webhook.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	acc, ok := accountOf(req.GetCredentials())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var found []json.RawMessage
	said, err := a.call(ctx, acc, "crm.contact.list", map[string]any{"select": []string{"ID"}, "start": -1}, &found)
	if err != nil {
		return nil, err
	}
	switch said.issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: acc.host,
			ImportStreams: []*v1.ResourceAccess{{Id: contactsStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
		}, nil
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: said.issue}, nil
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: said.issue}, nil
	}
}
