// Package eventbrite receives the tickets of an Eventbrite organization's events through a webhook it
// creates, and imports their attendees.
package eventbrite

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed eventbrite.png
var logo string

const (
	ID              = "eventbrite"
	SettingsVersion = 1

	ticketsTopic        = "tickets"
	attendeesStream     = "attendees"
	ticketsStream       = "tickets"
	tokenSetting        = "privateToken"
	organizationSetting = "organizationId"
	secretSetting       = "webhookToken"

	apiOrigin       = "https://www.eventbriteapi.com/v3"
	maxResponseSize = 16 << 20

	badContinuation = "BAD_CONTINUATION_TOKEN"
)

var (
	errResponse = errors.New("invalid Eventbrite response")
	objectID    = regexp.MustCompile(`^[0-9]{1,19}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The private token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Eventbrite", SettingsVersion: SettingsVersion,
		SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryScheduling()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on the Tickets subscription creates the webhook in Eventbrite with a token of its own in the address and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ticketsTopic, DisplayName: "Tickets"}},
			ImportStreams: []*v1.ImportStream{
				{Id: attendeesStream, DisplayName: "Attendees", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ticketsStream, DisplayName: "Past tickets", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"}},
			},
		},
		Description:      "Import the attendees of your Eventbrite events and react when a ticket is bought, canceled or used.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/eventbrite",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy your private token", Body: "In Eventbrite, open Account settings, Developer links, API keys, and copy the private token of your own account. If the account belongs to several organizations, also enter the ID of the one to connect."},
			{Title: "Receive tickets", Body: "Turn on the Tickets subscription. It creates a webhook in your organization, and turning it off removes it. Tickets sold to one email address in one order count as one person. Marketing consent and the answers to your order questions are not read."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["privateToken"],"properties":{"privateToken":{"type":"string","title":"Private token","description":"Copy it in Eventbrite under Developer links, API keys.","minLength":1,"maxLength":512,"writeOnly":true},"organizationId":{"type":"string","title":"Organization ID","description":"Needed only when the account belongs to several organizations.","pattern":"^[0-9]{1,19}$"}}}`,
	}
}

// issueOf reads an answer's status and the name of its error. Eventbrite answers 400 for a bad token too.
func issueOf(status int, name string) *v1.Issue {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized, name == "INVALID_AUTH", name == "INVALID_AUTH_HEADER":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case status == http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case status == http.StatusBadRequest, status == http.StatusNotFound, status == http.StatusConflict:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case status == http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// answer is what Eventbrite said to one request. status is 0 when it gave no answer the API would.
type answer struct {
	status int
	name   string // The error's.
}

func (a answer) issue() *v1.Issue { return issueOf(a.status, a.name) }

// call sends one request and decodes a successful answer into output. Only the name of an error is
// read, as its text can repeat the request.
func (a *Adapter) call(ctx context.Context, token, method, path string, query url.Values, input, output any) (answer, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return answer{}, errResponse
		}
		body = bytes.NewReader(payload)
	}
	target := apiOrigin + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return answer{}, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return answer{}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	result := answer{status: resp.StatusCode}
	reader := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var refusal struct{ Error string }
		// A refusal without a name is judged by its status alone.
		_ = reader.Decode(&refusal)
		result.name = refusal.Error
		return result, nil
	}
	if output != nil && reader.Decode(output) != nil {
		return answer{}, nil
	}
	return result, nil
}

type pagination struct {
	Continuation string
	More         bool `json:"has_more_items"`
}

// next is the token of the following page, empty on the last one.
func (p pagination) next(current string) (string, error) {
	if !p.More {
		return "", nil
	}
	if p.Continuation == "" || p.Continuation == current || len(p.Continuation) > 2048 {
		return "", errResponse
	}
	return p.Continuation, nil
}

func continued(token string) url.Values {
	query := url.Values{}
	if token != "" {
		query.Set("continuation", token)
	}
	return query
}

// organizations are those the token's holder is a member of.
func (a *Adapter) organizations(ctx context.Context, token string) ([]string, *v1.Issue, error) {
	var found []string
	for at := ""; ; {
		var page struct {
			Organizations []struct{ ID string }
			Pagination    pagination
		}
		got, err := a.call(ctx, token, http.MethodGet, "/users/me/organizations/", continued(at), nil, &page)
		if err != nil || got.issue() != nil {
			return nil, got.issue(), err
		}
		for _, one := range page.Organizations {
			if !objectID.MatchString(one.ID) {
				return nil, nil, errResponse
			}
			found = append(found, one.ID)
		}
		if at, err = page.Pagination.next(at); err != nil || at == "" {
			return found, nil, err
		}
	}
}

// bound holds the credentials to the organization the Connection is bound to.
func (a *Adapter) bound(ctx context.Context, values map[string]string, accountID string) (string, *v1.Issue, error) {
	token, wanted := values[tokenSetting], values[organizationSetting]
	if token == "" || (wanted != "" && wanted != accountID) {
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	all, issue, err := a.organizations(ctx, token)
	if err == nil && issue == nil && !slices.Contains(all, accountID) {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return token, issue, err
}

// CheckConnection names the organization: the one the Member entered, the one the Connection is bound
// to, or the only one there is.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	token := req.GetCredentials()[tokenSetting]
	if token == "" {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	all, issue, err := a.organizations(ctx, token)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	id, bound := req.GetCredentials()[organizationSetting], req.GetAccountId()
	switch {
	case id != "":
		if !slices.Contains(all, id) {
			return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
		}
	case bound != "":
		if !slices.Contains(all, bound) {
			return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
		}
		id = bound
	case len(all) == 1:
		id = all[0]
	case len(all) == 0:
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	default:
		// The Member has to say which one.
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(resource, path string) *v1.ResourceAccess {
		got, err := a.call(ctx, token, http.MethodGet, "/organizations/"+id+path, nil, nil, nil)
		issue := got.issue()
		if err != nil {
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		return &v1.ResourceAccess{Id: resource, Availability: access(issue), Issue: issue}
	}
	attendees := probe(attendeesStream, "/attendees/")
	tickets := &v1.ResourceAccess{Id: ticketsStream, Availability: attendees.Availability, Issue: attendees.Issue}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id,
		SubscriptionTopics: []*v1.ResourceAccess{probe(ticketsTopic, "/webhooks/")},
		ImportStreams:      []*v1.ResourceAccess{attendees, tickets},
	}, nil
}

func access(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}
