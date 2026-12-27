package yandexaudience

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// maxLifetime bounds the lifetime of a token, which Yandex may give in thousands of years.
	maxLifetime = 5 * 365 * 24 * 3600
	// refreshAfter is how often Yandex advises to refresh a token that lives long.
	refreshAfter = 90 * 24 * 3600
)

// OAuth authorizes an account by the page of Yandex. Yandex revokes only the tokens it issued for a
// device, and signs no callback, so neither a revocation nor a check of a callback is offered.
func (a *Adapter) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	switch req.GetOperation().(type) {
	case *v1.OAuthRequest_Begin:
		return begin(req), nil
	case *v1.OAuthRequest_Exchange:
		return a.exchange(ctx, req)
	case *v1.OAuthRequest_Refresh:
		return a.tokens(ctx, req, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {req.GetRefresh().GetRefreshToken()}})
	default:
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}
}

// begin asks for no scopes by name, which gives the token every right the app was registered with.
func begin(req *v1.OAuthRequest) *v1.OAuthResponse {
	begin := req.GetBegin()
	if req.GetClientId() == "" || begin.GetRedirectUri() == "" || begin.GetState() == "" {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	query := url.Values{
		"response_type": {"code"}, "client_id": {req.GetClientId()}, "redirect_uri": {begin.GetRedirectUri()},
		"state": {begin.GetState()}, "login_hint": {req.GetAccount()},
	}
	if challenge := begin.GetCodeChallenge(); challenge != "" {
		query.Set("code_challenge", challenge)
		query.Set("code_challenge_method", "S256")
	}
	return &v1.OAuthResponse{AuthorizationUrl: authorizeURL + "?" + query.Encode()}
}

// exchange takes the tokens of a code only when they are of the account the request names: the person
// may have signed in with another login on the page of Yandex.
func (a *Adapter) exchange(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	exchange := req.GetExchange()
	query, err := url.ParseQuery(exchange.GetCallbackQuery())
	if err != nil || exchange.GetState() == "" || query.Get("state") != exchange.GetState() ||
		len(query["code"]) != 1 || query.Get("code") == "" {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {query.Get("code")}}
	if verifier := exchange.GetCodeVerifier(); verifier != "" {
		form.Set("code_verifier", verifier)
	}
	response, err := a.tokens(ctx, req, form)
	if err != nil || response.GetTokens() == nil {
		return response, err
	}
	owner, refused, err := a.owner(ctx, response.GetTokens().GetAccessToken())
	switch {
	case err != nil:
		return nil, err
	case refused.status != 0:
		return oauthIssue(refused.issue()), nil
	case owner.Login != req.GetAccount() || owner.ClientID != req.GetClientId():
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	return response, nil
}

func (a *Adapter) tokens(ctx context.Context, req *v1.OAuthRequest, form url.Values) (*v1.OAuthResponse, error) {
	if req.GetClientId() == "" || req.GetClientSecret() == "" {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	form.Set("client_id", req.GetClientId())
	form.Set("client_secret", req.GetClientSecret())
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errResponse
	}
	call.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		// Yandex names the scopes only when it gave fewer than were asked for.
		Scope string `json:"scope"`
	}
	refused, err := a.send(call, &answer)
	if err != nil {
		return nil, err
	}
	switch refused.kind {
	case "invalid_grant", "bad_verification_code":
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	case "invalid_client", "unauthorized_client", "invalid_scope":
		// The app at Yandex is not the one configured, or Yandex has blocked it.
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	if refused.status != 0 {
		return oauthIssue(refused.issue()), nil
	}
	if answer.AccessToken == "" || answer.RefreshToken == "" || answer.ExpiresIn <= 0 {
		return nil, errResponse
	}
	// The refresh token ends together with the access token, so a caller that waited for the end could
	// no longer refresh. It is told of an earlier one.
	lifetime := min(answer.ExpiresIn, maxLifetime)
	return &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
		AccessToken: answer.AccessToken, RefreshToken: answer.RefreshToken,
		ExpiresInSeconds: max(1, min(lifetime/2, refreshAfter)), RefreshExpiresInSeconds: lifetime,
		GrantedScopes: strings.Fields(answer.Scope),
	}}, nil
}

type user struct {
	Login    string `json:"login"`
	ClientID string `json:"client_id"`
}

// owner is whose the token is, which Yandex tells of a token with any rights.
func (a *Adapter) owner(ctx context.Context, token string) (user, refusal, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodGet, userURL+"?format=json", nil)
	if err != nil {
		return user{}, unreachable, errResponse
	}
	call.Header.Set("Authorization", "OAuth "+token)
	var owner user
	refused, err := a.send(call, &owner)
	if err == nil && refused.status == 0 && owner.Login == "" {
		return user{}, unreachable, errResponse
	}
	return owner, refused, err
}

func oauthIssue(issue *v1.Issue) *v1.OAuthResponse { return &v1.OAuthResponse{Issue: issue} }
