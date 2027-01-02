package shopify_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

type oauthTransport func(*http.Request) (*http.Response, error)

func (f oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const (
	appSecret  = "example-app-secret"
	oauthState = "example-state"
)

// app is the store as it is before its authorization.
var app = &v1.Account{
	ProviderId: shopify.ID, SettingsVersion: 1, Id: "sample-store.myshopify.com",
	Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id", ClientSecret: appSecret}},
}

// callbackQuery is what Shopify brings the Member back with, after changes and before the signature.
func callbackQuery(changes url.Values) url.Values {
	query := url.Values{"code": {"example-code"}, "shop": {app.GetId()}, "state": {oauthState}, "timestamp": {"1800000000"}}
	maps.Copy(query, changes)
	maps.DeleteFunc(query, func(_ string, values []string) bool { return len(values) == 0 })
	return query
}

// with is the query and one more value of a field.
func with(query url.Values, key, value string) url.Values {
	query.Add(key, value)
	return query
}

// signature is the hmac field of a callback whose other fields are text.
func signature(text string) string { return signatureWith(text, appSecret) }

func signatureWith(text, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

func signedQuery(query url.Values) url.Values {
	return with(query, "hmac", signature(query.Encode()))
}

func TestShopifyExchangesOnlyVerifiedCallbacks(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		var calls atomic.Int32
		executor := executorFor(t, mode, &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			assert.Equal(t, "https://sample-store.myshopify.com/admin/oauth/access_token", req.URL.String())
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			// The token is an expiring offline one.
			assert.Equal(t, url.Values{
				"expiring": {"1"}, "code": {"example-code"}, "client_id": {"example-app-id"}, "client_secret": {appSecret},
			}, req.PostForm)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
				`{"access_token":"example-access","refresh_token":"example-refresh","expires_in":3600,"refresh_token_expires_in":7776000,"scope":"read_customers,read_orders"}`))}, nil
		})})
		exchange := func(query url.Values) *v1.OAuthResponse {
			t.Helper()
			response, err := executor.OAuth(t.Context(), &v1.OAuthRequest{Account: app, Operation: &v1.OAuthRequest_Exchange{
				Exchange: &v1.OAuthExchange{CallbackQuery: query.Encode(), State: oauthState},
			}})
			require.NoError(t, err)
			return response
		}
		refused := exchange(with(callbackQuery(nil), "hmac", "bad"))
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, refused.GetIssue().GetKind())
		assert.Nil(t, refused.GetTokens())
		assert.Zero(t, calls.Load())
		// The signature is of this very text, the fields in the order of their names.
		const text = "code=example-code&shop=sample-store.myshopify.com&state=example-state&timestamp=1800000000"
		exchanged := exchange(with(callbackQuery(nil), "hmac", signature(text)))
		assert.Nil(t, exchanged.GetIssue())
		assert.Empty(t, cmp.Diff(&v1.OAuthTokens{
			AccessToken: "example-access", RefreshToken: "example-refresh", ExpiresInSeconds: 3600, RefreshExpiresInSeconds: 7776000,
			GrantedScopes: []string{"read_customers", "read_orders"},
		}, exchanged.GetTokens(), protocmp.Transform()))
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestShopifyAuthorizationURL(t *testing.T) {
	begin := func(t *testing.T, mode, shop string) *v1.OAuthResponse {
		t.Helper()
		response, err := executorFor(t, mode, nil).OAuth(t.Context(), &v1.OAuthRequest{
			Account: &v1.Account{
				ProviderId: shopify.ID, SettingsVersion: 1, Id: shop,
				Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id"}},
			},
			Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{State: oauthState, RedirectUri: "https://console.example.com/callback"}},
		})
		require.NoError(t, err)
		return response
	}
	t.Run("a store", func(t *testing.T) {
		each(t, func(t *testing.T, mode string) {
			redirect, err := url.Parse(begin(t, mode, "sample-store.myshopify.com").GetAuthorizationUrl())
			require.NoError(t, err)
			assert.Equal(t, "https", redirect.Scheme)
			assert.Equal(t, "sample-store.myshopify.com", redirect.Host)
			assert.Equal(t, "/admin/oauth/authorize", redirect.Path)
			assert.Equal(t, url.Values{
				"client_id": {"example-app-id"}, "redirect_uri": {"https://console.example.com/callback"},
				"state": {oauthState}, "scope": {"read_customers,read_orders"},
			}, redirect.Query())
		})
	})
	t.Run("an unrelated host", func(t *testing.T) {
		each(t, func(t *testing.T, mode string) {
			response := begin(t, mode, "sample-store.myshopify.com.example.com")
			assert.Empty(t, response.GetAuthorizationUrl())
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, response.GetIssue().GetKind())
		})
	})
}

func TestShopifyVerifiesACallbackWithoutExchangingIt(t *testing.T) {
	for name, test := range map[string]struct {
		query    url.Values
		verified bool
	}{
		"signed":            {signedQuery(callbackQuery(nil)), true},
		"no signature":      {callbackQuery(nil), false},
		"wrong signature":   {with(callbackQuery(nil), "hmac", strings.Repeat("0", 64)), false},
		"another shop":      {signedQuery(callbackQuery(url.Values{"shop": {"another-store.myshopify.com"}})), false},
		"another state":     {signedQuery(callbackQuery(url.Values{"state": {"another-state"}})), false},
		"missing shop":      {signedQuery(callbackQuery(url.Values{"shop": nil})), false},
		"missing state":     {signedQuery(callbackQuery(url.Values{"state": nil})), false},
		"missing code":      {signedQuery(callbackQuery(url.Values{"code": nil})), false},
		"missing timestamp": {signedQuery(callbackQuery(url.Values{"timestamp": nil})), false},
		"repeated field":    {with(signedQuery(callbackQuery(nil)), "code", "another-code"), false},
		// The signature is right, so the repetition alone refuses it.
		"repeated field, signed": {signedQuery(callbackQuery(url.Values{"code": {"example-code", "another-code"}})), false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				var calls atomic.Int32
				executor := executorFor(t, mode, &http.Client{Transport: oauthTransport(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return nil, errors.New("a verification must send nothing")
				})})
				response, err := executor.OAuth(t.Context(), &v1.OAuthRequest{Account: app, Operation: &v1.OAuthRequest_VerifyCallback{
					VerifyCallback: &v1.OAuthVerifyCallback{State: oauthState, CallbackQuery: test.query.Encode()},
				}})
				require.NoError(t, err)
				issue := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
				if test.verified {
					issue = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
				}
				assert.Equal(t, test.verified, response.GetCallbackVerified())
				assert.Equal(t, issue, response.GetIssue().GetKind())
				assert.Nil(t, response.GetTokens())
				assert.Zero(t, calls.Load())
			})
		})
	}
}

func TestAnAppWithoutASecretVerifiesNoCallback(t *testing.T) {
	query := callbackQuery(nil)
	// Anyone can sign with an empty key.
	signed := with(query, "hmac", signatureWith(query.Encode(), "")).Encode()
	account := &v1.Account{
		ProviderId: shopify.ID, SettingsVersion: 1, Id: app.GetId(),
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example-app-id"}},
	}
	each(t, func(t *testing.T, mode string) {
		response, err := executorFor(t, mode, nil).OAuth(t.Context(), &v1.OAuthRequest{Account: account, Operation: &v1.OAuthRequest_VerifyCallback{
			VerifyCallback: &v1.OAuthVerifyCallback{State: oauthState, CallbackQuery: signed},
		}})
		require.NoError(t, err)
		assert.False(t, response.GetCallbackVerified())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, response.GetIssue().GetKind())
	})
}

func TestShopifyRefusedCodeAndRefusedAccess(t *testing.T) {
	t.Run("refresh", func(t *testing.T) {
		each(t, func(t *testing.T, mode string) {
			executor := executorFor(t, mode, &http.Client{Transport: oauthTransport(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, "https://sample-store.myshopify.com/admin/oauth/access_token", req.URL.String())
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
			})})
			refreshed, err := executor.OAuth(t.Context(), &v1.OAuthRequest{
				Account: app, Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "example-refresh"}},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, refreshed.GetIssue().GetKind())
		})
	})
	t.Run("check", func(t *testing.T) {
		each(t, func(t *testing.T, mode string) {
			executor := executorFor(t, mode, adminAPI(t, func(string, object) any { return failure("ACCESS_DENIED") }))
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: shop})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, report.GetIssue().GetKind())
		})
	})
}
