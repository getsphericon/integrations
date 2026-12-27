// Package pipedrive imports the people of a Pipedrive company and receives the changes of its deals.
package pipedrive

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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

	baseURL         = "https://api.pipedrive.com"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid Pipedrive response")

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Pipedrive", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCRM()},
		RequestHeaders: []string{"Authorization"},
		DataSource: &v1.DataSourceDefinition{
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

// call sends one request with the user's token and decodes a successful answer into output. status
// is 0 when Pipedrive gave none.
func (a *Adapter) call(ctx context.Context, token, method, path string, input, output any) (status int, err error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("X-Api-Token", token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if succeeded(resp.StatusCode) && output != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return resp.StatusCode, errResponse
		}
	}
	// Pipedrive's edge refuses a token that goes on after a 429 with a page of its own, not an answer
	// of the API: it says nothing of what the token may read.
	if resp.StatusCode == http.StatusForbidden && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return http.StatusTooManyRequests, nil
	}
	return resp.StatusCode, nil
}

func succeeded(status int) bool { return status == http.StatusOK || status == http.StatusCreated }

func statusIssue(status int) *v1.Issue {
	switch {
	case succeeded(status):
		return nil
	case status == http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case status == http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status == http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// CheckConnection names the company by its id, which stays the same when the token is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	token := req.GetCredentials()[tokenSetting]
	if token == "" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var user struct {
		Data struct {
			CompanyID int64 `json:"company_id"`
		}
	}
	status, err := a.call(ctx, token, http.MethodGet, "/v1/users/me", nil, &user)
	if err != nil {
		return nil, err
	}
	switch issue := statusIssue(status); issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	}
	if user.Data.CompanyID <= 0 {
		return nil, errResponse
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: strconv.FormatInt(user.Data.CompanyID, 10),
	}, nil
}
