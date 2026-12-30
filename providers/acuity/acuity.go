// Package acuity receives the appointments of an Acuity Scheduling account through webhooks it creates,
// and imports the appointments it holds.
package acuity

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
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

	apiOrigin = "https://acuityscheduling.com/api/v1"
)

var (
	errResponse = errors.New("invalid Acuity Scheduling response")
	signature   = webhookhmac.Scheme{SignatureHeader: "X-Acuity-Signature", Encoding: webhookhmac.Base64}
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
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

// call sends one request with the account's credentials and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, c credentials, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetBasicAuth(c.user, c.key)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, apiOrigin+path, output)
}

// account is the id of the user the credentials read, which stays the same when the key is reset.
func (a *Adapter) account(ctx context.Context, c credentials) (string, *v1.Issue, error) {
	var me struct {
		ID int64 `exchange:"required"`
	}
	answer, err := a.call(ctx, c, http.MethodGet, "/me", nil, &me)
	if err != nil || answer.Issue != nil {
		return "", answer.Issue, err
	}
	if me.ID <= 0 {
		return "", nil, errResponse
	}
	return strconv.FormatInt(me.ID, 10), nil, nil
}

// bound reads the credentials and holds them to the account the Connection is bound to.
func (a *Adapter) bound(ctx context.Context, values map[string]string, accountID string) (credentials, *v1.Issue, error) {
	c, ok := credentialsOf(values)
	if !ok {
		return c, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	id, issue, err := a.account(ctx, c)
	if err == nil && issue == nil && id != accountID {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return c, issue, err
}

func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	c, ok := credentialsOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	id, issue, err := a.account(ctx, c)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(resource, path string) *v1.ResourceAccess {
		answer, err := a.call(ctx, c, http.MethodGet, path, nil, new([]json.RawMessage))
		issue := answer.Issue
		if err != nil {
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		return &v1.ResourceAccess{Id: resource, Availability: access(issue), Issue: issue}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		SubscriptionTopics: []*v1.ResourceAccess{probe(appointmentsTopic, "/webhooks")},
		ImportStreams:      []*v1.ResourceAccess{probe(appointmentsStream, "/appointments?max=1&excludeForms=true")},
	}, nil
}

func access(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}
