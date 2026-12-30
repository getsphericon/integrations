// Package metaads keeps custom audiences of a Meta ad account in step with lists of people.
package metaads

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

//go:embed metaads.png
var logo string

const (
	ID              = "meta-ads"
	SettingsVersion = 1

	accountSetting = "adAccountId"
	tokenSetting   = "accessToken"

	baseURL = "https://graph.facebook.com/v27.0"
)

var (
	// requestTimeout ends a request that gets no answer long before the call that makes it does.
	requestTimeout = time.Minute

	errResponse = errors.New("invalid Meta response")
	accountID   = regexp.MustCompile(`^(?:act_)?([0-9]{1,32})$`)
	objectID    = regexp.MustCompile(`^[0-9]{1,32}$`)
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, AdAudiences: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Meta Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryAdvertising()},
		// Meta publishes no smallest size, so none is named: it says itself when an audience is too small.
		AdAudiences:      &v1.AdAudienceDefinition{},
		Description:      "Show ads on Facebook and Instagram to the people of a segment, or keep the ads away from them.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/meta-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a Meta app", Body: "In the Meta app dashboard, create a Business app of your own in the business portfolio that owns the ad account."},
			{Title: "Create an access token", Body: "In Meta Business Settings, add an admin system user, assign it the ad account with full control and the app, and generate a token for the app with the permission ads_management. Choose a token that never expires. Leave Require app secret off in the app's advanced settings."},
			{Title: "Accept the audience terms", Body: "A person of the business, not the system user, has to accept the Custom Audience terms once: open https://business.facebook.com/ads/manage/customaudiences/tos/?act= followed by the digits of the ad account ID, without act_."},
			{Title: "What Meta gets", Body: "Only hashes of email addresses and phone numbers are sent, as SHA-256."},
			{Title: "An emptied segment", Body: "When nobody is left in the segment, the audience is deleted. Ads that use it stop, and they cannot be restarted on it."},
			{Title: "Tell people about it", Body: "The Custom Audience terms ask you to have a lawful ground for passing on the data of people, and to remove those who opt out."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"x-identity":["adAccountId"],"required":["adAccountId","accessToken"],"properties":{"adAccountId":{"type":"string","title":"Ad account ID","description":"The number of your ad account, with or without act_. Ads Manager shows it in the list of accounts and in the address of the page.","pattern":"^(act_)?[0-9]{1,32}$"},"accessToken":{"type":"string","title":"Access token","description":"A system user token of your own Meta app with the permission ads_management. Create it in Meta Business Settings under Users, System users.","minLength":1,"maxLength":4096,"writeOnly":true}}}`,
	}
}

// account is one ad account and the token that reaches it.
type account struct {
	*Adapter
	id, token string
}

// account reads the settings, which have to name the account the caller has saved, if it has one.
func (a *Adapter) account(credentials map[string]string, saved string) (*account, bool) {
	named := accountID.FindStringSubmatch(credentials[accountSetting])
	token := credentials[tokenSetting]
	if named == nil || token == "" || (saved != "" && saved != named[1]) {
		return nil, false
	}
	return &account{Adapter: a, id: named[1], token: token}, true
}

// refusal is a request Meta did not carry out, by the issue and the codes of its answer. The text of an
// answer can repeat the request, so it is never read.
type refusal struct {
	issue         *v1.Issue
	code, subcode int
}

func (r refusal) Error() string { return "Meta refused: " + r.issue.GetKind().String() }

// busy is a request that may succeed later.
func busy() refusal {
	return refusal{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
}

// codesOf are the codes of an answer, zero when it has no envelope of an error.
func codesOf(body []byte) (code, subcode int) {
	var answer struct {
		Error struct {
			Code    int `json:"code"`
			Subcode int `json:"error_subcode"`
		} `json:"error"`
	}
	// An answer without the envelope is judged by its status alone.
	_ = json.Unmarshal(body, &answer)
	return answer.Error.Code, answer.Error.Subcode
}

// unknownObject is what Meta says of an object that the token may not see, and of one that is not there.
func unknownObject(code, subcode int) bool { return code == 803 || (code == 100 && subcode == 33) }

// explain reads what Meta's codes say beside the status.
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status >= 200 && answer.Status < 300 {
		return nil
	}
	code, subcode := codesOf(answer.Body)
	// is matches a number that Meta's documentation does not say to be a code or a subcode.
	is := func(numbers ...int) bool {
		return slices.Contains(numbers, code) || slices.Contains(numbers, subcode)
	}
	var kind v1.IssueKind
	switch {
	case code == 190, code == 102:
		kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	case code == 4, code == 17, code == 32, code == 341, code == 613, code >= 80000 && code < 80100:
		kind = v1.IssueKind_ISSUE_KIND_THROTTLED
	// The terms are not accepted, a look-alike is built on the audience, or Meta has flagged it.
	case is(1870090, 1870034, 2656, 1713230):
		kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	// The list is longer than Meta takes.
	case code == 2650 && subcode == 1870144:
		kind = v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	case unknownObject(code, subcode), code == 10, code >= 200 && code < 300, code == 294, code == 2654 && subcode == 1713092:
		kind = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	// Any other invalid request, as Meta answers when the app asks for its secret with every call.
	case code == 100:
		kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	// An unknown error, a service that is down and a temporary block pass whatever the status
	// (https://developers.facebook.com/docs/graph-api/guides/error-handling), and so does what is said of a
	// session of a replacement.
	case code == 1, code == 2, code == 368, code == 2650:
		kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	default:
		return nil
	}
	return &v1.Issue{Kind: kind}
}

// issueIn takes a refusal out of err.
func issueIn(err error) (*v1.Issue, error) {
	if refused, ok := errors.AsType[refusal](err); ok {
		return refused.issue, nil
	}
	return nil, err
}

// call sends one request and decodes a successful answer into output, unless it is nil. What Meta did not
// carry out is a refusal.
func (a *account) call(ctx context.Context, method, path string, params url.Values, output any) error {
	timed, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request := a.service.Request(timed).SetAuthToken(a.token)
	if method == http.MethodPost {
		request.SetFormDataFromValues(params)
	} else {
		request.SetQueryParamsFromValues(params)
	}
	answer, err := a.service.Do(request, method, baseURL+path, output)
	switch {
	case ctx.Err() != nil && (err != nil || answer.Issue != nil):
		return ctx.Err()
	case err != nil && timed.Err() != nil:
		return busy()
	case err != nil:
		return err
	case answer.Issue == nil:
		return nil
	}
	code, subcode := codesOf(answer.Body)
	answer.Issue.ErrorCode = int32(code) //nolint:gosec // Meta's codes are small
	return refusal{issue: answer.Issue, code: code, subcode: subcode}
}

// CheckConnection reads the ad account: whether the token reaches it, whether it is active and whether the
// Custom Audience terms are accepted.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var read struct {
		ID     string          `json:"account_id"`
		Status int             `json:"account_status"`
		Terms  json.RawMessage `json:"tos_accepted"`
	}
	err := held.call(ctx, http.MethodGet, "/act_"+held.id, url.Values{"fields": {"account_id,account_status,tos_accepted"}}, &read)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && (read.ID != held.id || read.Status == 0) {
		err = errResponse
	}
	if err != nil {
		issue, rest := issueIn(err)
		if rest != nil {
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		return unavailable(issue), nil
	}
	var terms struct {
		Audiences int `json:"custom_audience_tos"`
	}
	// Terms that nobody accepted may be left out, or written as something else than an object.
	_ = json.Unmarshal(read.Terms, &terms)
	// An account in its grace period still runs ads.
	const active, gracePeriod = 1, 9
	if (read.Status != active && read.Status != gracePeriod) || terms.Audiences != 1 {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: held.id}, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNAVAILABLE
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		access = v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
