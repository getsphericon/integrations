// Package yandexaudience keeps segments of Yandex Audience in step with lists of people.
package yandexaudience

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

//go:embed yandexaudience.png
var logo string

const (
	ID              = "yandex-audience"
	SettingsVersion = 1

	authorizeURL  = "https://oauth.yandex.ru/authorize"
	tokenURL      = "https://oauth.yandex.ru/token"
	userURL       = "https://login.yandex.ru/info"
	managementURL = "https://api-audience.yandex.ru/v1/management/"
)

var errResponse = errors.New("invalid Yandex response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), OAuth: adapter, Connection: adapter, AdAudiences: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Yandex Audience", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryAdvertising()},
		Oauth:            &v1.OAuthSetup{SupportsPkce: true, UnsignedCallback: true},
		AdAudiences:      &v1.AdAudienceDefinition{MinimumMembers: minimumMembers},
		Description:      "Show ads in Yandex Direct to the people of a segment, or keep the ads away from them.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/yandex-audience",
		SetupSections: []*v1.SetupSection{
			{Title: "Use the login of the ads", Body: "Connect the Yandex login that runs your campaigns in Yandex Direct. A segment belongs to the login that made it."},
			{Title: "Have at least 100 people", Body: "Yandex Audience takes a list of 100 people or more, and shows ads to it once it has recognized 100 of them. A shorter list makes no segment."},
			{Title: "Allow a day for processing", Body: "Yandex can take up to 24 hours to process a list, a changed one included."},
			{Title: "Tell people about it", Body: "The rules of Yandex Audience ask you to have a lawful ground for passing on the data of people, and to tell them that you do."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"x-identity":["login"],"required":["login"],"properties":{"login":{"type":"string","title":"Yandex login","description":"The login that runs your campaigns in Yandex Direct, as id.yandex.ru shows it, in lowercase.","pattern":"^[a-z0-9][a-z0-9.@_-]{0,127}$"}}}`,
	}
}

// kindOf is the error_type of the Audience API or the error of the OAuth server. The text of a refusal can
// repeat the request, so only its kind is read.
func kindOf(body []byte) string {
	var refused struct {
		Error  string `json:"error"`
		Errors []struct {
			Type string `json:"error_type"`
		} `json:"errors"`
	}
	// A body that cannot be read has no kind.
	_ = json.Unmarshal(body, &refused)
	if len(refused.Errors) != 0 {
		return refused.Errors[0].Type
	}
	return refused.Error
}

// manage asks the Audience API at path, which is below managementURL, with a form of the people as it is
// and anything else as JSON.
func (a *Adapter) manage(ctx context.Context, token, method, path string, query url.Values, body, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthScheme("OAuth").SetAuthToken(token).SetQueryParamsFromValues(query)
	switch form := body.(type) {
	case nil:
	case *peoplefile.Form:
		request.SetBody(form.Content).SetContentLength(form.Length).SetContentType(form.ContentType)
	default:
		request.SetBody(body)
	}
	return a.service.Do(request, method, managementURL+path, output)
}

// CheckConnection reads whose token it is and one segment, since an authorization may lack the rights
// to the audiences.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	account, token := req.GetOauth().GetAccount(), req.GetOauth().GetAccessToken()
	if account == "" || token == "" || (req.GetAccountId() != "" && req.GetAccountId() != account) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	owner, issue, err := a.owner(ctx, token)
	if err == nil && issue == nil {
		if owner.Login != account {
			return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
		}
		var list segmentList
		var answer exchange.Answer
		answer, err = a.manage(ctx, token, http.MethodGet, "segments", url.Values{"limit": {"1"}}, nil, &list)
		issue = answer.Issue
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account}, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
