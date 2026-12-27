// Package telegramads keeps audiences of phone numbers of a Telegram Ads account in step with lists of
// people.
package telegramads

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed telegramads.png
var logo string

const (
	ID              = "telegram-ads"
	SettingsVersion = 1

	tokenSetting = "accessToken"

	baseURL         = "https://promoteapi.telegram.org/"
	maxResponseSize = 4 << 20
	maxAccountID    = 128
)

var (
	// requestTimeout ends a request that gets no answer long before the call that makes it does. It is long,
	// since a first batch that Telegram carries out after its repeat empties the audience again.
	requestTimeout = 2 * time.Minute

	errResponse = errors.New("invalid Telegram Ads response")
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The access token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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
	status int
	// code is Telegram's. It is only compared, and never written to an error or a log.
	code string
	// wait is how many seconds Telegram asks to wait, 0 when it names none.
	wait int
}

const inProgress = "IDEMPOTENT_REQUEST_IN_PROGRESS"

func (r refusal) Error() string { return "Telegram Ads refused: " + r.issue().GetKind().String() }

func (r refusal) throttled() bool {
	return r.status == http.StatusTooManyRequests || strings.HasPrefix(r.code, "FLOOD_WAIT_")
}

func (r refusal) issue() *v1.Issue {
	ends := func(suffixes ...string) bool {
		for _, suffix := range suffixes {
			if strings.HasSuffix(r.code, suffix) {
				return true
			}
		}
		return false
	}
	switch {
	case r.throttled():
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case strings.HasPrefix(r.code, "ACCESS_TOKEN_"), r.code == "" && r.status == http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	// Audiences, or something else, is not enabled for the account.
	case ends("_DISABLED"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case r.code == "MAIN_ACCOUNT_REQUIRED", ends("_DENIED", "_FORBIDDEN"), r.code == "" && r.status == http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case ends("_REQUIRED", "_INVALID", "_TOO_LONG", "_TOO_SHORT", "_TOO_MANY", "_EMPTY"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// issueIn takes a refusal out of err.
func issueIn(err error) (*v1.Issue, error) {
	if refused, ok := errors.AsType[refusal](err); ok {
		return refused.issue(), nil
	}
	return nil, err
}

// call sends one request and decodes the result of a success into output. What Telegram did not carry out is
// a refusal. Telegram answers most failures with the status 200.
func (a *account) call(ctx context.Context, method string, params map[string]any, output any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return errResponse
	}
	request, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(request, http.MethodPost, baseURL+method, bytes.NewReader(body))
	if err != nil {
		return errResponse
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return refusal{}
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	decoded := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&answer)
	succeeded := resp.StatusCode >= 200 && resp.StatusCode < 300
	if decoded != nil && succeeded {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errResponse
	}
	if !succeeded || !answer.OK {
		refused := refusal{status: resp.StatusCode, code: answer.Error}
		if seconds, ok := strings.CutPrefix(answer.Error, "FLOOD_WAIT_"); ok {
			refused.wait = wait(seconds)
		} else if resp.StatusCode == http.StatusTooManyRequests {
			refused.wait = wait(resp.Header.Get("Retry-After"))
		}
		return refused
	}
	if json.Unmarshal(answer.Result, output) != nil {
		return errResponse
	}
	return nil
}

// wait reads a number of seconds, 0 when it is none.
func wait(value string) int {
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < 0 {
		return 0
	}
	return seconds
}

// CheckConnection reads the account of the token, and asks for one audience: an account may have no
// audiences enabled.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	held, ok := a.account(req.GetCredentials())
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
	if err == nil && req.GetAccountId() != "" && req.GetAccountId() != read.ID {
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
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE:
		access = v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
