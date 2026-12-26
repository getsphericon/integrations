// Package vkads imports the leads of the lead forms of a VK Ads account and keeps its audiences in step with
// lists of people.
package vkads

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed vkads.png
var logo string

const (
	ID              = "vk-ads"
	SettingsVersion = 1

	leadsStream     = "leads"
	baseURL         = "https://ads.vk.ru"
	tokenPath       = "/api/v2/oauth2/token.json"
	leadsPath       = "/api/v1/lead_ads/leads.json"
	maxResponseSize = 4 << 20
)

var errResponse = errors.New("invalid VK Ads response")

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret and the token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "VK Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryAdvertising()},
		Oauth:      &v1.OAuthSetup{Grant: v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{{
				Id: leadsStream, DisplayName: "Leads", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
				// VK Ads tells nobody of a new lead, and a person who left one waits for an answer.
				ReadsChanges: true, ReconcileInterval: durationpb.New(5 * time.Minute),
			}},
		},
		AdAudiences:      &v1.AdAudienceDefinition{MinimumMembers: minimumMembers},
		Description:      "Receive the leads of your VK Ads lead forms within minutes, and show ads to the people of a segment or keep ads away from them.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/vk-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Ask for access to the API", Body: "In your VK Ads account, open Settings, API access, and send a request. VK reviews it."},
			{Title: "Copy the keys", Body: "Once access is given, copy the client ID and the client secret from the same page. VK shows the secret for a short time only, so save it at once."},
			{Title: "Keep a token free", Body: "VK Ads gives one account at most five access tokens at a time, for all the programs that use these keys. This connection keeps one, and each failed attempt to connect can use another. At the limit nothing more can connect until a token ends, which an unused one does after a month. VK can also delete them all at once through its API, which stops every program that uses the keys."},
			{Title: "Ask for the email address", Body: "A lead form asks for a name and a phone number by default. Add the email question to the form to reach people by email too."},
			{Title: "No marketing consent", Body: "A lead form holds an agreement to process personal data, not one to receive marketing, so people from leads receive no marketing email until you record their consent."},
			{Title: "Audiences for ads", Body: "A list of at least 100 people becomes an audience of your account. Choose it in the settings of an ad group, to show the ads to these people or to leave them out."},
			{Title: "What VK gets", Body: "Only hashes of email addresses and phone numbers are sent. VK takes email hashes as MD5 only, and says that it recognizes fewer people by them than by plain addresses."},
			{Title: "Tell people about it", Body: "The rules of VK Ads ask you to have the consent of people to pass on their data for advertising."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"x-identity":["clientId"],"required":["clientId","clientSecret"],"properties":{"clientId":{"type":"string","title":"Client ID","description":"In VK Ads, open Settings, API access, and copy the client ID.","pattern":"^[A-Za-z0-9_-]{1,128}$"},"clientSecret":{"type":"string","title":"Client secret","description":"Shown next to the client ID for a short time after access is given.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
	}
}

// issueOf is what the status of an answer says of the account or of the service.
func issueOf(status int) v1.CheckIssue {
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// send sends one request and decodes a successful answer into output, unless it is nil. A status of zero is
// no answer.
func (a *Adapter) send(req *http.Request, output any) (status int, err error) {
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, req.Context().Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusBadRequest:
		// The text of a refusal can repeat the request, so only the codes of an upload are read.
		if upload, ok := output.(*uploaded); ok {
			_ = json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(upload)
		}
		return resp.StatusCode, nil
	default:
		return resp.StatusCode, nil
	}
	if output != nil && json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output) != nil {
		return resp.StatusCode, errResponse
	}
	return resp.StatusCode, nil
}

// OAuth issues and refreshes the token of the account's own keys. VK Ads revokes only every token of an
// account at once, so none is revoked here.
func (a *Adapter) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	form := url.Values{"client_id": {req.GetClientId()}, "client_secret": {req.GetClientSecret()}}
	refresh := req.GetRefresh().GetRefreshToken()
	switch {
	case req.GetClientCredentials() != nil:
		form.Set("grant_type", "client_credentials")
	case req.GetRefresh() != nil:
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refresh)
	default:
		return &v1.OAuthResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	if req.GetClientId() == "" || req.GetClientSecret() == "" || req.GetAccount() != req.GetClientId() {
		return &v1.OAuthResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+tokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errResponse
	}
	call.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		// VK Ads writes it as a number or as a string.
		ExpiresIn json.Number `json:"expires_in"`
	}
	status, err := a.send(call, &tokens)
	if err != nil {
		return nil, err
	}
	issue := issueOf(status)
	switch {
	case status == http.StatusForbidden && refresh == "":
		// The account has all the tokens VK Ads allows it.
		issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case status == http.StatusBadRequest:
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.OAuthResponse{Issue: issue}, nil
	}
	expires, err := tokens.ExpiresIn.Int64()
	if err != nil || expires <= 0 || tokens.AccessToken == "" {
		return nil, errResponse
	}
	if tokens.RefreshToken == "" {
		tokens.RefreshToken = refresh
	}
	return &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
		AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken, ExpiresInSeconds: expires,
	}}, nil
}

func (a *Adapter) leads(ctx context.Context, token string, query url.Values) ([]lead, v1.CheckIssue, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+leadsPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
	}
	call.Header.Set("Authorization", "Bearer "+token)
	var list struct{ Items *[]lead }
	status, err := a.send(call, &list)
	if issue := issueOf(status); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	if list.Items == nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
	}
	return *list.Items, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// CheckConnection reads one lead: an account may have a token and no right to its leads. The account is
// named by its client ID.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	account := req.GetOauth().GetAccount()
	if account == "" || req.GetOauth().GetAccessToken() == "" || (req.GetAccountId() != "" && req.GetAccountId() != account) {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	_, issue, err := a.leads(ctx, req.GetOauth().GetAccessToken(), url.Values{"limit": {"1"}})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account,
		ImportStreams: []*v1.ResourceAccess{{Id: leadsStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
	}, nil
}

func unavailable(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue {
	case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
