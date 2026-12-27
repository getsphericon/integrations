// Package yandexaudience keeps segments of Yandex Audience in step with lists of people.
package yandexaudience

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

//go:embed yandexaudience.png
var logo string

const (
	ID              = "yandex-audience"
	SettingsVersion = 1

	authorizeURL    = "https://oauth.yandex.ru/authorize"
	tokenURL        = "https://oauth.yandex.ru/token"
	userURL         = "https://login.yandex.ru/info"
	managementURL   = "https://api-audience.yandex.ru/v1/management/"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid Yandex response")

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret, the token and the list must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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

// refusal is what Yandex said of a request it did not carry out. The zero refusal is of one it did.
type refusal struct {
	status int
	// kind is the error_type of the Audience API or the error of the OAuth server.
	kind string
}

func (r refusal) issue() *v1.Issue {
	switch r.status {
	case 0:
		return nil
	case http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// unreachable is the refusal of a service that gave no answer.
var unreachable = refusal{status: http.StatusServiceUnavailable}

// send sends one request and decodes a successful answer into output. Its error is the caller's own
// deadline or an answer that cannot be read.
func (a *Adapter) send(req *http.Request, output any) (refusal, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return unreachable, req.Context().Err()
	}
	defer func() { _ = resp.Body.Close() }()
	body := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if resp.StatusCode == http.StatusOK {
		if body.Decode(output) != nil {
			return unreachable, errResponse
		}
		return refusal{}, nil
	}
	// The text of a refusal can repeat the request, so only its kind is read.
	var refused struct {
		Error  string `json:"error"`
		Errors []struct {
			Type string `json:"error_type"`
		} `json:"errors"`
	}
	_ = body.Decode(&refused)
	kind := refused.Error
	if len(refused.Errors) != 0 {
		kind = refused.Errors[0].Type
	}
	return refusal{status: resp.StatusCode, kind: kind}, nil
}

// manage asks the Audience API at path, which is below managementURL.
func (a *Adapter) manage(ctx context.Context, token, method, path string, query url.Values, body *peoplefile.Form, output any) (refusal, error) {
	target := managementURL + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return unreachable, errResponse
	}
	if body != nil {
		req.Body, req.ContentLength = io.NopCloser(body.Content), body.Length
		req.Header.Set("Content-Type", body.ContentType)
	}
	req.Header.Set("Authorization", "OAuth "+token)
	return a.send(req, output)
}

// CheckConnection reads whose token it is and one segment, since an authorization may lack the rights
// to the audiences.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	account, token := req.GetOauth().GetAccount(), req.GetOauth().GetAccessToken()
	if account == "" || token == "" || (req.GetAccountId() != "" && req.GetAccountId() != account) {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	owner, refused, err := a.owner(ctx, token)
	if err == nil && refused.status == 0 {
		if owner.Login != account {
			return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
		}
		var list segmentList
		refused, err = a.manage(ctx, token, http.MethodGet, "segments", url.Values{"limit": {"1"}}, nil, &list)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		refused = unreachable
	}
	if refused.status != 0 {
		return unavailable(refused.issue()), nil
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
