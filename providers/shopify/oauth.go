package shopify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func (a *Adapter) OAuth(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	shop := req.GetAccount().GetId()
	if !shopDomain.MatchString(shop) {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	switch req.GetOperation().(type) {
	case *v1.OAuthRequest_Begin:
		return begin(req), nil
	case *v1.OAuthRequest_Exchange:
		return a.exchange(ctx, req)
	case *v1.OAuthRequest_VerifyCallback:
		return verifyCallback(req), nil
	case *v1.OAuthRequest_Refresh:
		return a.tokens(ctx, req, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {req.GetRefresh().GetRefreshToken()}})
	case *v1.OAuthRequest_Revoke:
		return a.revoke(ctx, shop, req.GetRevoke().GetAccessToken())
	default:
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}
}

func begin(req *v1.OAuthRequest) *v1.OAuthResponse {
	clientID, begin := req.GetAccount().GetOauthClient().GetClientId(), req.GetBegin()
	if clientID == "" || begin.GetRedirectUri() == "" || begin.GetState() == "" {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	query := url.Values{
		"client_id": {clientID}, "redirect_uri": {begin.GetRedirectUri()},
		"state": {begin.GetState()}, "scope": {strings.Join(requiredScopes[:], ",")},
	}
	return &v1.OAuthResponse{AuthorizationUrl: "https://" + req.GetAccount().GetId() + "/admin/oauth/authorize?" + query.Encode()}
}

func (a *Adapter) exchange(ctx context.Context, req *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	code, ok := authorizationCode(req, req.GetExchange().GetState(), req.GetExchange().GetCallbackQuery())
	if !ok {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	return a.tokens(ctx, req, url.Values{"code": {code}, "expiring": {"1"}})
}

func verifyCallback(req *v1.OAuthRequest) *v1.OAuthResponse {
	if _, ok := authorizationCode(req, req.GetVerifyCallback().GetState(), req.GetVerifyCallback().GetCallbackQuery()); !ok {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	return &v1.OAuthResponse{CallbackVerified: true}
}

// authorizationCode is the code of a callback Shopify signed for the attempt of state and the shop of
// req.
func authorizationCode(req *v1.OAuthRequest, state, callbackQuery string) (string, bool) {
	secret := req.GetAccount().GetOauthClient().GetClientSecret()
	query, err := url.ParseQuery(callbackQuery)
	if err != nil || secret == "" || state == "" ||
		query.Get("state") != state || query.Get("shop") != req.GetAccount().GetId() ||
		query.Get("timestamp") == "" || query.Get("code") == "" || !validCallback(query, secret) {
		return "", false
	}
	return query.Get("code"), true
}

func validCallback(query url.Values, secret string) bool {
	for _, values := range query {
		if len(values) != 1 {
			return false
		}
	}
	imprint, err := hex.DecodeString(query.Get("hmac"))
	if err != nil {
		return false
	}
	query.Del("hmac")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(query.Encode()))
	return hmac.Equal(imprint, mac.Sum(nil))
}

func (a *Adapter) tokens(ctx context.Context, req *v1.OAuthRequest, form url.Values) (*v1.OAuthResponse, error) {
	client := req.GetAccount().GetOauthClient()
	if client.GetClientId() == "" || client.GetClientSecret() == "" ||
		(form.Get("grant_type") == "refresh_token" && form.Get("refresh_token") == "") {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	form.Set("client_id", client.GetClientId())
	form.Set("client_secret", client.GetClientSecret())
	var response struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		Scope            string `json:"scope"`
		ExpiresIn        int64  `json:"expires_in"`
		RefreshExpiresIn int64  `json:"refresh_token_expires_in"`
	}
	status, issue, err := a.call(a.service.Request(ctx).SetFormDataFromValues(form), req.GetAccount().GetId(), "/admin/oauth/access_token", "", &response)
	// The token endpoint answers 400 to a code or a refresh token it does not take (RFC 6749, 5.2).
	if status == http.StatusBadRequest {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	if issue != nil || err != nil {
		return oauthIssue(issue), err
	}
	if response.AccessToken == "" || response.RefreshToken == "" || response.ExpiresIn <= 0 || response.RefreshExpiresIn <= 0 {
		return nil, errResponse
	}
	scopes := strings.FieldsFunc(response.Scope, func(r rune) bool { return r == ',' || r == ' ' })
	slices.Sort(scopes)
	return &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
		AccessToken: response.AccessToken, RefreshToken: response.RefreshToken,
		ExpiresInSeconds: response.ExpiresIn, RefreshExpiresInSeconds: response.RefreshExpiresIn,
		GrantedScopes: slices.Compact(scopes),
	}}, nil
}

func (a *Adapter) revoke(ctx context.Context, shop, token string) (*v1.OAuthResponse, error) {
	if token == "" {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var response struct {
		Data struct {
			Uninstall *struct {
				UserErrors []json.RawMessage `json:"userErrors"`
			} `json:"appUninstall"`
		}
	}
	request := a.service.Request(ctx).SetBody(map[string]any{"query": "mutation { appUninstall { userErrors { code } } }"})
	_, issue, err := a.call(request, shop, graphqlPath, token, &response)
	if err != nil || issue != nil {
		return oauthIssue(issue), err
	}
	if response.Data.Uninstall == nil || len(response.Data.Uninstall.UserErrors) > 0 {
		return oauthIssue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	}
	return &v1.OAuthResponse{}, nil
}

func oauthIssue(issue *v1.Issue) *v1.OAuthResponse {
	return &v1.OAuthResponse{Issue: issue}
}
