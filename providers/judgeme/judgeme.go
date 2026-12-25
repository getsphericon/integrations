// Package judgeme receives the reviews people leave through a store's Judge.me and imports the past
// ones.
package judgeme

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
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed judgeme.png
var logo string

const (
	ID              = "judge-me"
	SettingsVersion = 1

	reviewsTopic  = "reviews"
	reviewsStream = "reviews"
	shopSetting   = "shopDomain"
	tokenSetting  = "apiToken"
	keySetting    = "signingKey"

	baseURL         = "https://api.judge.me/api/v1"
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Judge.me response")
	domain      = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9-]{2,63}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Judge.me", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCommerce()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingKey":{"type":"string","title":"Webhook signing key","description":"Judge.me signs with the private API token. Turning on the Reviews subscription saves it. Leave this empty.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: reviewsTopic, DisplayName: "Reviews"}},
			ImportStreams: []*v1.ImportStream{{
				Id: reviewsStream, DisplayName: "Past reviews", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
			}},
		},
		Description:      "Receive the reviews your customers leave in Judge.me, and import the past ones.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/judge-me",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the API token", Body: "In the Judge.me admin, open Settings, Integrations, View API token. Copy the Private API token, not the public one, and the Shop domain shown beside it."},
			{Title: "Receive reviews", Body: "Turn on Reviews. The webhook is created in Judge.me for you."},
			{Title: "No marketing consent", Body: "A review records no consent, and neither a consent nor an opt-out is read from Judge.me. A person receives no marketing email until you record their consent."},
			{Title: "Imported reviews", Body: "Reviews imported into Judge.me from another shop, app or file, and those the store created itself, are not reported. Judge.me sends nothing for imported or synced reviews, so those synced from the Shop app, Etsy or Google never arrive as they happen."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["shopDomain","apiToken"],"properties":{"shopDomain":{"type":"string","title":"Shop domain","description":"The shop domain Judge.me shows beside the API token, such as example.myshopify.com.","minLength":3,"maxLength":255},"apiToken":{"type":"string","title":"Private API token","description":"The private API token of the store in Judge.me.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

type shop struct{ domain, token string }

// shopOf reads the account. The domain names it, so it is written one way.
func shopOf(credentials map[string]string) (shop, v1.CheckIssue) {
	name := strings.ToLower(strings.TrimSpace(credentials[shopSetting]))
	name = strings.TrimSuffix(strings.TrimPrefix(name, "https://"), "/")
	if len(name) > 253 || !domain.MatchString(name) {
		return shop{}, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	}
	if credentials[tokenSetting] == "" {
		return shop{}, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return shop{domain: name, token: credentials[tokenSetting]}, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
}

// boundShop is shopOf for an operation of an account checked earlier, which credentials of another
// shop do not reach.
func boundShop(credentials map[string]string, account string) (shop, v1.CheckIssue) {
	s, issue := shopOf(credentials)
	if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && s.domain != account {
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return s, issue
}

// call sends one request and decodes a successful answer into output. The issue says why Judge.me
// refused it or gave no readable answer. The body of a refusal is not read: it can repeat the request.
func (a *Adapter) call(ctx context.Context, s shop, method, path string, query url.Values, input, output any) (int, v1.CheckIssue, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set("shop_domain", s.domain)
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path+"?"+query.Encode(), body)
	if err != nil {
		return 0, 0, errResponse
	}
	req.Header.Set("X-Api-Token", s.token)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		if output != nil && json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output) != nil {
			return status, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, ctx.Err()
		}
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status == http.StatusUnauthorized:
		return status, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return status, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusTooManyRequests:
		return status, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	case status == http.StatusBadRequest, status == http.StatusPaymentRequired, status == http.StatusNotFound,
		status == http.StatusUnprocessableEntity:
		return status, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	default:
		return status, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
}

// CheckConnection reads one review with the token. The account is the shop's domain, which stays the
// same when the token is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		state := v1.CheckState_CHECK_STATE_UNAVAILABLE
		if issue == v1.CheckIssue_CHECK_ISSUE_THROTTLED || issue == v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE {
			state = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}
	}
	s, issue := shopOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	var page reviewPage
	_, issue, err := a.call(ctx, s, http.MethodGet, "/reviews", url.Values{"per_page": {"1"}}, nil, &page)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.domain}, nil
}
