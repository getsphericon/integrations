// Package typeform receives the responses people give to the forms of a Typeform account and imports
// the past ones.
package typeform

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/samber/lo"
)

//go:embed typeform.png
var logo string

const (
	ID              = "typeform"
	SettingsVersion = 1

	responsesTopic  = "responses"
	responsesStream = "responses"
	tokenSetting    = "accessToken"
	centerSetting   = "dataCenter"
	secretSetting   = "webhookSecret"
	orgSetting      = "organizationId"
	formsParameter  = "formIds"

	pageSize     = 200
	maxFormPages = 10
	// throttlePause is waited out before a throttled request is tried again: Typeform takes two
	// requests a second.
	throttlePause = 500 * time.Millisecond
)

// hosts are the API of each data center a Typeform account can keep its responses in.
var hosts = map[string]string{"us": "api.typeform.com", "eu": "api.eu.typeform.com", "typeform.eu": "api.typeform.eu"}

var (
	errResponse = errors.New("invalid Typeform response")
	formID      = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)
)

const formsSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to read, separated by commas, at most 20. A form's ID is the last part of its link, after /to/.","pattern":"^[A-Za-z0-9]{1,32}( *, *[A-Za-z0-9]{1,32}){0,19}$"}}}`

// topicSchema takes fewer forms than the import: at two requests a second, one call has time to list
// the forms and to add and remove the webhooks of ten.
const topicSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to receive, separated by commas, at most 10. A form's ID is the last part of its link, after /to/.","pattern":"^[A-Za-z0-9]{1,32}( *, *[A-Za-z0-9]{1,32}){0,9}$"}}}`

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ConsentForms: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Typeform", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryForms()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				AccountConsentForms:    true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookSecret"],"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"A long random value of your own. Typeform signs every response with it.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: responsesTopic, DisplayName: "Form responses", ParametersSchemaJson: topicSchema}},
			ImportStreams: []*v1.ImportStream{{
				Id: responsesStream, DisplayName: "Past responses", Reader: v1.ImportReader_IMPORT_READER_EVENTS,
				SyncModes: []string{"backfill"}, ParametersSchemaJson: formsSchema,
			}},
		},
		Description:      "Receive the responses to your Typeform forms as they are submitted, with each person's own answer to your consent question.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/typeform",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a personal token", Body: "In Typeform, open your account menu, Account, Personal tokens, and generate a token with the scopes workspaces:read, forms:read, responses:read and webhooks:write. Choose the data center your account keeps its responses in. If you belong to several organizations, enter the ID of the one to connect."},
			{Title: "Ask for the email address", Body: "A form needs exactly one email question, the respondent's own. A response to a form with several of them, or without an answer to it, is ignored. Hidden fields are not read."},
			{Title: "Choose the consent question", Body: "A response gets no marketing email until the person has agreed to it. Add an optional Legal, Yes/No or Checkbox question with Required turned off, and choose it here before you receive responses."},
			{Title: "Receive responses", Body: "Set a webhook secret, list the IDs of your forms, at most 10, and turn on Form responses. The webhooks are created in Typeform for you. A form you create later is not received until you add its ID to the list."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["accessToken"],"properties":{"accessToken":{"type":"string","title":"Personal token","description":"A Typeform personal token. Create it in Typeform under Account, Personal tokens.","minLength":1,"maxLength":512,"writeOnly":true},"organizationId":{"type":"string","title":"Organization ID","description":"Needed only when your token sees several organizations. In Typeform, open the Organization menu, Admin settings: the ID follows /accounts/ in the address bar.","maxLength":64},"dataCenter":{"type":"string","title":"Data center","description":"Where your Typeform account keeps its responses. Ask Typeform if you are not sure.","default":"us","oneOf":[{"const":"us","title":"United States (api.typeform.com)"},{"const":"eu","title":"European Union (api.eu.typeform.com)"},{"const":"typeform.eu","title":"European Union, typeform.eu accounts (api.typeform.eu)"}]}}}`,
	}
}

// account is what a request to Typeform is made with.
type account struct{ host, token string }

func accountOf(credentials map[string]string) (account, *v1.Issue) {
	center := credentials[centerSetting]
	if center == "" {
		center = "us"
	}
	acc := account{host: hosts[center], token: credentials[tokenSetting]}
	switch {
	case acc.host == "":
		return acc, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case acc.token == "":
		return acc, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return acc, nil
}

// explain reads the code of a 403, which Typeform answers to a wrong token too.
func explain(answer exchange.Answer) *v1.Issue {
	var refusal struct{ Code string }
	// An answer without a code is judged by its status alone.
	_ = json.Unmarshal(answer.Body, &refusal)
	if answer.Status == http.StatusForbidden && (refusal.Code == "AUTHENTICATION_ERROR" || refusal.Code == "INVALID_AUTHORIZATION") {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return nil
}

// call sends one request with the account's token and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, acc account, method, path string, input, output any) (int, *v1.Issue, error) {
	request := a.service.Request(ctx).SetAuthToken(acc.token)
	if input != nil {
		request.SetBody(input)
	}
	answer, err := a.service.Do(request, method, "https://"+acc.host+path, output)
	return answer.Status, answer.Issue, err
}

// ofForm reads the answer about a form the Member named: one that is not there is theirs to set right.
func ofForm(status int, issue *v1.Issue) *v1.Issue {
	if status == http.StatusNotFound {
		issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return issue
}

// patient is call, tried again while Typeform throttles it and there is time left before until.
func (a *Adapter) patient(ctx context.Context, until time.Time, acc account, method, path string, input, output any) (int, *v1.Issue, error) {
	for {
		status, issue, err := a.call(ctx, acc, method, path, input, output)
		if err != nil || issue.GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || time.Until(until) <= throttlePause {
			return status, issue, err
		}
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(throttlePause):
		}
	}
}

type listedForm struct {
	ID      string
	Updated string                     `json:"last_updated_at"`
	Links   struct{ Responses string } `json:"_links"`
}

type formsPage struct {
	// The documentation does not say how an empty list is answered, so the total is required instead.
	Total *int `json:"total_items" exchange:"required"`
	Pages int  `json:"page_count"`
	Items []listedForm
}

// forms reads every form the token sees, the most recently updated first. A throttled page is waited
// for until the given time.
func (a *Adapter) forms(ctx context.Context, acc account, until time.Time) ([]listedForm, *v1.Issue, error) {
	var all []listedForm
	for page := 1; page <= maxFormPages; page++ {
		var list formsPage
		query := url.Values{
			"page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)},
			"sort_by": {"last_updated_at"}, "order_by": {"desc"},
		}
		_, issue, err := a.patient(ctx, until, acc, http.MethodGet, "/forms?"+query.Encode(), nil, &list)
		if err != nil || issue != nil {
			return nil, issue, err
		}
		all = append(all, lo.Filter(list.Items, func(form listedForm, _ int) bool { return formID.MatchString(form.ID) })...)
		if page >= list.Pages {
			break
		}
	}
	return all, nil, nil
}

// organizations reads the organizations that own the workspaces of the token.
func (a *Adapter) organizations(ctx context.Context, acc account) ([]string, *v1.Issue, error) {
	var owners []string
	for page := 1; ; page++ {
		var list struct {
			Pages int `json:"page_count"`
			// A token sees a workspace at least.
			Items []struct {
				Account string `json:"account_id"`
			} `exchange:"required"`
		}
		query := url.Values{"page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)}}
		_, issue, err := a.call(ctx, acc, http.MethodGet, "/workspaces?"+query.Encode(), nil, &list)
		if err != nil || issue != nil {
			return nil, issue, err
		}
		for _, workspace := range list.Items {
			if workspace.Account != "" && !slices.Contains(owners, workspace.Account) {
				owners = append(owners, workspace.Account)
			}
		}
		if page >= list.Pages {
			return owners, nil, nil
		}
	}
}

// CheckConnection names the organization that owns the workspaces of the token, which stays the same
// when the token is replaced. A token that sees several is connected to the one the Member names, or
// else stays with the one it is bound to, so that joining another does not rename the account.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		state := v1.CheckState_CHECK_STATE_UNAVAILABLE
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
			state = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}
	}
	acc, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return refused(issue), nil
	}
	owners, issue, err := a.organizations(ctx, acc)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	owner := strings.TrimSpace(req.GetAccount().GetCredentials().GetValues()[orgSetting])
	switch {
	case len(owners) == 0:
		return nil, errResponse
	case owner == "" && len(owners) == 1:
		owner = owners[0]
	case owner == "" && slices.Contains(owners, req.GetAccount().GetId()):
		owner = req.GetAccount().GetId()
	case owner == "":
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	case !slices.Contains(owners, owner):
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	}
	_, issue, err = a.call(ctx, acc, http.MethodGet, "/forms?page_size=1", nil, new(formsPage))
	if err != nil {
		// A slow read of the forms leaves only them unknown.
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	topic := &v1.ResourceAccess{Id: responsesTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE, Issue: issue}
	if issue != nil {
		topic.Availability = refused(issue).Access
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: owner, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}
