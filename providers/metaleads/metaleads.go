// Package metaleads receives the leads of the instant forms of a Facebook Page's ads (Meta Lead Ads).
package metaleads

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed metaleads.png
var logo string

const (
	ID              = "meta-lead-ads"
	SettingsVersion = 1

	leadsTopic       = "leads"
	pageSetting      = "pageId"
	tokenSetting     = "accessToken"
	appSetting       = "appId"
	appSecretSetting = "appSecret"

	baseURL = "https://graph.facebook.com/v27.0"
)

var (
	errResponse = errors.New("invalid Meta response")
	objectID    = regexp.MustCompile(`^[0-9]{1,32}$`)
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ConsentForms: adapter, Topics: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Meta Lead Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryAdvertising()},
		RequestHeaders: []string{signature.SignatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				AccountConsentForms:    true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["appId","appSecret"],"properties":{"appId":{"type":"string","title":"App ID","description":"The ID of your Meta app. Find it in the app dashboard under App settings, Basic.","pattern":"^[0-9]{1,32}$"},"appSecret":{"type":"string","title":"App secret","description":"Shown next to the App ID. Meta signs every lead notification with it.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: leadsTopic, DisplayName: "Leads"}},
		},
		Description:      "Receive the leads of your Facebook and Instagram lead ads as they come in, with the answers people gave in the form.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/meta-lead-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a Meta app", Body: "In the Meta app dashboard, create a Business app of your own for this Page. An app has one address for the events of its Pages, so use one app per Page."},
			{Title: "Create an access token", Body: "In Meta Business Settings, add a system user, assign the Page and the app to it, and generate a token with the permissions leads_retrieval, pages_show_list, pages_read_engagement, pages_manage_metadata, pages_manage_ads and ads_management."},
			{Title: "Allow access to leads", Body: "If your business limits who may see leads, open Leads access in Business Settings and add both the system user and the app for this Page. Leave Require app secret off in the app's advanced settings."},
			{Title: "Choose the consent question", Body: "Save the app's ID and secret. A lead gets no marketing email until the person has agreed to it. Add an optional consent checkbox to the form's custom disclaimer and choose it here before you receive leads: an earlier lead keeps no consent."},
			{Title: "Receive leads", Body: "Turn on Leads. The webhook is registered in the Meta app for you."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"x-identity":["pageId"],"required":["pageId","accessToken"],"properties":{"pageId":{"type":"string","title":"Page ID","description":"The ID of the Facebook Page your lead ads run for. Find it in the Page's settings under Page transparency, or in Business Settings, Pages.","pattern":"^[0-9]{1,32}$"},"accessToken":{"type":"string","title":"Access token","description":"A system user token that may read the Page and its leads. Create it in Meta Business Settings under Users, System users.","minLength":1,"maxLength":4096,"writeOnly":true}}}`,
	}
}

// failure is why Meta did not carry out a request. The zero value is a request carried out.
type failure struct {
	cause *v1.Issue
	code  int
}

func (f failure) issue() *v1.Issue { return f.cause }

func (f failure) ok() bool { return f.cause == nil }

// codeOf is the code of an answer, zero when it has no envelope of an error.
func codeOf(body []byte) int {
	var refusal struct{ Error struct{ Code int } }
	// An answer without the envelope is judged by its status alone.
	_ = json.Unmarshal(body, &refusal)
	return refusal.Error.Code
}

// explain reads what Meta's codes say beside the status.
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status >= 200 && answer.Status < 300 {
		return nil
	}
	var kind v1.IssueKind
	switch code := codeOf(answer.Body); {
	case code == 4, code == 17, code == 32, code == 341, code == 613, code >= 80000 && code < 80100:
		kind = v1.IssueKind_ISSUE_KIND_THROTTLED
	case code == 190, code == 102:
		kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	case code == 10, code >= 200 && code < 300:
		kind = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	case code == 100, code == 803:
		kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	// An unknown error, a service that is down and a temporary block pass whatever the status
	// (https://developers.facebook.com/docs/graph-api/guides/error-handling).
	case code == 1, code == 2, code == 368:
		kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	// A code not known here says nothing of the token, and a lead given up as denied is lost.
	case code != 0 && (answer.Status == http.StatusUnauthorized || answer.Status == http.StatusForbidden):
		kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	default:
		return nil
	}
	return &v1.Issue{Kind: kind}
}

// call sends one request and decodes a successful answer into output. What Meta did not carry out is
// the failure. Meta's error text can repeat the request, so only its codes are read.
func (a *Adapter) call(ctx context.Context, token, method, path string, params url.Values, output any) (failure, error) {
	request := a.service.Request(ctx).SetAuthToken(token)
	if method == http.MethodPost {
		request.SetFormDataFromValues(params)
	} else {
		request.SetQueryParamsFromValues(params)
	}
	answer, err := a.service.Do(request, method, baseURL+path, output)
	if answer.Issue == nil {
		return failure{}, err
	}
	code := codeOf(answer.Body)
	answer.Issue.ErrorCode = int32(code) //nolint:gosec // Meta's codes are small
	return failure{cause: answer.Issue, code: code}, err
}

type page struct {
	ID    string `exchange:"required"`
	Name  string
	Token string `json:"access_token"`
}

// page reads the Page with its own token, which reads its forms and leads whoever the given token is of.
func (a *Adapter) page(ctx context.Context, id, token string) (page, failure, error) {
	var p page
	if !objectID.MatchString(id) || token == "" {
		return p, failure{cause: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	answer, err := a.call(ctx, token, http.MethodGet, "/"+id, url.Values{"fields": {"id,name,access_token"}}, &p)
	if err != nil || !answer.ok() {
		return p, answer, err
	}
	if p.ID != id {
		return p, answer, errResponse
	}
	if p.Token == "" {
		p.Token = token
	}
	return p, answer, nil
}

// CheckConnection reads the Page, then one form and one of its leads: Meta lets a business withhold
// the leads from a token that may read all the rest.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	id := req.GetAccount().GetCredentials().GetValues()[pageSetting]
	p, answer, err := a.page(ctx, id, req.GetAccount().GetCredentials().GetValues()[tokenSetting])
	if err != nil {
		return nil, err
	}
	switch issue := answer.issue(); issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, nil
	default:
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: issue}, nil
	}
	// The Page itself has answered: a slow read of its leads leaves only them unknown.
	answer, err = a.readsLeads(ctx, p)
	if err != nil {
		answer = failure{cause: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	}
	access := &v1.ResourceAccess{Id: leadsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE, Issue: answer.issue()}
	switch access.Issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		access.Availability = v1.CheckState_CHECK_STATE_UNKNOWN
	default:
		access.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id, SubscriptionTopics: []*v1.ResourceAccess{access},
	}, nil
}

func (a *Adapter) readsLeads(ctx context.Context, p page) (failure, error) {
	one := url.Values{"fields": {"id"}, "limit": {"1"}}
	var forms struct {
		Data []struct{ ID string } `exchange:"required"`
	}
	answer, err := a.call(ctx, p.Token, http.MethodGet, "/"+p.ID+"/leadgen_forms", one, &forms)
	if err != nil || !answer.ok() || len(forms.Data) == 0 {
		return answer, err
	}
	if !objectID.MatchString(forms.Data[0].ID) {
		return answer, errResponse
	}
	var leads struct {
		Data []struct{} `exchange:"required"`
	}
	return a.call(ctx, p.Token, http.MethodGet, "/"+forms.Data[0].ID+"/leads", one, &leads)
}
