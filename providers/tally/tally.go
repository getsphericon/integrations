// Package tally receives the responses people give to the forms of a Tally account and imports the
// past ones.
package tally

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed tally.png
var logo string

const (
	ID              = "tally"
	SettingsVersion = 1

	responsesTopic  = "responses"
	responsesStream = "responses"
	keySetting      = "apiKey"
	secretSetting   = "webhookSecret"
	formsParameter  = "formIds"

	baseURL         = "https://api.tally.so"
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Tally response")
	formID      = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)
)

const formsSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to read, separated by commas, at most 20. A form's ID is the last part of its link, after /r/.","pattern":"^[A-Za-z0-9]{1,32}( *, *[A-Za-z0-9]{1,32}){0,19}$"}}}`

// topicSchema takes fewer forms than the import: one call lists and writes the webhooks of each.
const topicSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to receive, separated by commas, at most 10. A form's ID is the last part of its link, after /r/.","pattern":"^[A-Za-z0-9]{1,32}( *, *[A-Za-z0-9]{1,32}){0,9}$"}}}`

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Tally", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryForms()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookSecret"],"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"A long random value of your own. Tally signs every response with it.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: responsesTopic, DisplayName: "Form responses", ParametersSchemaJson: topicSchema}},
			ImportStreams: []*v1.ImportStream{{
				Id: responsesStream, DisplayName: "Past responses", Reader: v1.ImportReader_IMPORT_READER_EVENTS,
				SyncModes: []string{"backfill"}, ParametersSchemaJson: formsSchema,
			}},
		},
		Description:      "Receive the responses to your Tally forms as they are submitted, and import the past ones.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/tally",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Tally, open Settings, API keys, and create a key. It acts as the user who creates it and can reach all that user's forms."},
			{Title: "Ask for the email address", Body: "A form needs exactly one email question, the respondent's own. A response to a form with several of them, or without an answer to it, is ignored. Hidden fields are not read."},
			{Title: "No marketing consent", Body: "A response records no consent, whatever the form asks: Tally does not tell what the person was shown. A person receives no marketing email until you record their consent."},
			{Title: "Receive responses", Body: "Set a webhook secret, list the IDs of your forms, at most 10, and turn on Form responses. The webhooks are created in Tally for you. A form you create later is not received until you add its ID to the list."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A Tally API key. Create it in Tally under Settings, API keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request and decodes a successful answer into output. The issue says why Tally
// refused it or gave no answer. The body of a refusal is not read: it can repeat the request.
func (a *Adapter) call(ctx context.Context, key, method, path string, input, output any) (int, *v1.Issue, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, nil, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return 0, nil, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		if output != nil && json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output) != nil {
			return status, nil, errResponse
		}
		return status, nil, nil
	case status == http.StatusUnauthorized:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case status == http.StatusForbidden:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	case status == http.StatusTooManyRequests:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	case status == http.StatusBadRequest, status == http.StatusPaymentRequired, status == http.StatusNotFound:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	default:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
}

// CheckConnection names the organization of the key's user, which stays the same when the key is
// replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		state := v1.CheckState_CHECK_STATE_UNAVAILABLE
		if issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED || issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			state = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}
	}
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var user struct {
		Organization string `json:"organizationId"`
	}
	_, issue, err := a.call(ctx, key, http.MethodGet, "/users/me", nil, &user)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	if user.Organization == "" {
		return nil, errResponse
	}
	_, issue, err = a.call(ctx, key, http.MethodGet, "/forms?limit=1", nil, nil)
	if err != nil {
		// A slow read of the forms leaves only them unknown.
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	topic := &v1.ResourceAccess{Id: responsesTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE, Issue: issue}
	if issue != nil {
		topic.Availability = refused(issue).Access
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: user.Organization, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}
