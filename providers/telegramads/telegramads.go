// Package telegramads keeps audiences of phone numbers of a Telegram Ads account in step with lists of
// people.
package telegramads

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed telegramads.png
var logo string

const (
	ID              = "telegram-ads"
	SettingsVersion = 1

	tokenSetting = "accessToken"

	baseURL      = "https://promoteapi.telegram.org/"
	maxAccountID = 128
)

var (
	// requestTimeout ends a request that gets no answer long before the call that makes it does. It is long,
	// since a first batch that Telegram carries out after its repeat empties the audience again.
	requestTimeout = 2 * time.Minute

	errResponse = errors.New("invalid Telegram Ads response")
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
		ProviderId: ID, DisplayName: "Telegram Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryAdvertising()},
		// Telegram names no smallest size: an audience is too small only when it is empty.
		AdAudiences:      &v1.AdAudienceDefinition{MinimumMembers: 1},
		Description:      "Show ads in Telegram to the people of a segment, or keep the ads away from them. Telegram takes phone numbers only.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/telegram-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the access token", Body: "Signed in to Telegram Ads as the owner of the advertiser account, open https://ads.telegram.org/account/api and copy the token."},
			{Title: "Audiences have to be enabled", Body: "Not every Telegram Ads account has audiences. The connection check asks for setup when yours does not: ask Telegram Ads support to enable them."},
			{Title: "Phone numbers only", Body: "Telegram takes phone numbers only, and no email addresses. People without a phone number are left out of the audience."},
			{Title: "What Telegram gets", Body: "Only SHA-256 hashes of phone numbers are sent."},
			{Title: "While a list is replaced", Body: "The audience keeps its ID and is filled again, so for a short time it holds only a part of the list. Ads that leave these people out may reach some of them meanwhile. After a failure the audience holds part of the list until the next try succeeds, which is an hour later at the earliest."},
			{Title: "Long names", Body: "Telegram Ads takes short titles, so a long name is cut there and ends in a few characters that tell it apart."},
			{Title: "An emptied segment", Body: "When nobody with a phone number is left in the segment, the audience is emptied and kept, so that ads can go on naming it."},
			{Title: "Tell people about it", Body: "You need the consents to pass on the data of these people for advertising, and have to remove those who opt out."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["accessToken"],"properties":{"accessToken":{"type":"string","title":"Access token","description":"The API token of your Telegram Ads account, from https://ads.telegram.org/account/api.","minLength":1,"maxLength":4096,"writeOnly":true}}}`,
	}
}

// account is the Telegram Ads account a token belongs to.
type account struct {
	*Adapter
	token string
}

func (a *Adapter) account(credentials map[string]string) (*account, bool) {
	token := credentials[tokenSetting]
	if token == "" {
		return nil, false
	}
	return &account{Adapter: a, token: token}, true
}

// refusal is a request Telegram did not carry out. A status of zero is no answer at all.
type refusal struct {
	issue  *v1.Issue
	status int
	// code is Telegram's. It is only compared, and never written to an error or a log.
	code string
	// wait is how many seconds Telegram asks to wait, 0 when it names none.
	wait int
	// unread is a success whose answer cannot be read.
	unread bool
}

const inProgress = "IDEMPOTENT_REQUEST_IN_PROGRESS"

func (r refusal) Error() string { return "Telegram Ads refused: " + r.issue.GetKind().String() }

// busy is a request that may succeed later.
func busy() *v1.Issue { return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE} }

// reply is the envelope of every answer.
type reply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// explain reads Telegram's code. Telegram answers most failures with the status 200.
func explain(answer exchange.Answer) *v1.Issue {
	var said reply
	// An answer that cannot be read is judged by its status alone.
	if json.Unmarshal(answer.Body, &said) != nil || (said.OK && answer.Status >= 200 && answer.Status < 300) {
		return nil
	}
	code := said.Error
	ends := func(suffixes ...string) bool {
		for _, suffix := range suffixes {
			if strings.HasSuffix(code, suffix) {
				return true
			}
		}
		return false
	}
	var kind v1.IssueKind
	switch seconds, flood := strings.CutPrefix(code, "FLOOD_WAIT_"); {
	case flood:
		issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		if wait, err := strconv.Atoi(seconds); err == nil && wait > 0 {
			issue.RetryAfter = &durationpb.Duration{Seconds: int64(wait)}
		}
		return issue
	case answer.Status == http.StatusTooManyRequests:
		return nil
	case strings.HasPrefix(code, "ACCESS_TOKEN_"):
		kind = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	// Audiences, or something else, is not enabled for the account.
	case ends("_DISABLED"):
		kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	case code == "MAIN_ACCOUNT_REQUIRED", ends("_DENIED", "_FORBIDDEN"):
		kind = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	case ends("_REQUIRED", "_INVALID", "_TOO_LONG", "_TOO_SHORT", "_TOO_MANY", "_EMPTY"):
		kind = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
	// A code that is not known may pass, and so may a success that is none without one.
	case code != "", answer.Status >= 200 && answer.Status < 300:
		return busy()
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

// call sends one request and decodes the result of a success into output. What Telegram did not carry out is
// a refusal.
func (a *account) call(ctx context.Context, method string, params map[string]any, output any) error {
	timed, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var said reply
	answer, err := a.service.Do(a.service.Request(timed).SetAuthToken(a.token).SetBody(params), http.MethodPost, baseURL+method, &said)
	switch succeeded := answer.Status >= 200 && answer.Status < 300; {
	case ctx.Err() != nil && (err != nil || answer.Issue != nil):
		return ctx.Err()
	case err != nil && timed.Err() != nil:
		return refusal{issue: busy()}
	case err != nil:
		return err
	case answer.Issue != nil:
		var refused reply
		unread := succeeded && answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE &&
			json.Unmarshal(answer.Body, &refused) != nil
		// A body that cannot be read leaves the code empty.
		_ = json.Unmarshal(answer.Body, &refused)
		return refusal{issue: answer.Issue, status: answer.Status, code: refused.Error, wait: waitOf(refused.Error, answer), unread: unread}
	case json.Unmarshal(said.Result, output) != nil:
		return refusal{issue: busy(), status: answer.Status, unread: true}
	}
	return nil
}

// waitOf is the wait Telegram names in a flood code, or else with a 429.
func waitOf(code string, answer exchange.Answer) int {
	if seconds, ok := strings.CutPrefix(code, "FLOOD_WAIT_"); ok {
		wait, err := strconv.Atoi(seconds)
		if err != nil || wait < 0 {
			return 0
		}
		return wait
	}
	if answer.Status == http.StatusTooManyRequests {
		return int(answer.Issue.GetRetryAfter().GetSeconds())
	}
	return 0
}

// CheckConnection reads the account of the token, and asks for one audience: an account may have no
// audiences enabled.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	held, ok := a.account(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var read struct {
		ID string `json:"account_id"`
	}
	err := held.call(ctx, "getCurrentAccount", map[string]any{}, &read)
	if err == nil && (read.ID == "" || len(read.ID) > maxAccountID) {
		err = errResponse
	}
	// The token of another account than the saved one says nothing of the saved one.
	if err == nil && req.GetAccount().GetId() != "" && req.GetAccount().GetId() != read.ID {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	if err == nil {
		_, err = held.page(ctx, map[string]any{"limit": 1})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		issue, rest := issueIn(err)
		if rest != nil {
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		return unavailable(issue), nil
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: read.ID}, nil
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNAVAILABLE
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		access = v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
