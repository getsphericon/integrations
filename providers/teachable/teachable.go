// Package teachable imports the users and paid transactions of a Teachable school and receives its
// enrollment and transaction webhooks.
package teachable

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed teachable.png
var logo string

const (
	ID              = "teachable"
	SettingsVersion = 1

	usersStream        = "users"
	transactionsStream = "transactions"
	keySetting         = "apiKey"
	webhookToken       = "webhookToken"
	origin             = "https://developers.teachable.com"
	maxResponseSize    = 4 << 20
	// How many of the first users are read to find the owner, within the school's 100 requests a minute.
	ownerReads = 10
)

var (
	errResponse = errors.New("invalid Teachable response")
	// An id is a part of a path, so it is digits and nothing else.
	recordID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Teachable", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookToken"],"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"A long random value of your own, of letters, digits, hyphens and underscores, added to the webhook address as its token parameter.","minLength":16,"maxLength":128,"pattern":"^[A-Za-z0-9_-]+$","writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{
				{Id: usersStream, DisplayName: "Users", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"}},
				{Id: transactionsStream, DisplayName: "Transactions", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}},
			},
		},
		Description:      "Import the users and paid transactions of a Teachable school and react to enrollments, completed courses, payments and refunds.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/teachable",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In your school's admin, open Settings, API and choose Create API Key. Only the school owner sees this page, and the API needs a plan that includes it."},
			{Title: "Choose what to import", Body: "Import the users and past paid transactions of the school. Teachable's API tells no marketing consent, so imported people receive no marketing email until you record one."},
			{Title: "Add the webhook", Body: "Set a webhook token. In your school's admin, open Settings, Webhooks, choose Add Webhook and paste the address shown for this source with ?token= and your token after it, or &token= when the address already has a question mark. Choose Custom and select New enrollment, Enrollment completed, New transaction and Transaction refunded."},
			{Title: "Keep the webhook on", Body: "Teachable turns a webhook off after failed deliveries. Re-enable it from its Edit page under Settings, Webhooks."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"An API key of the school, from Settings, API.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// statusIssue reads the status of an answer. A 400, a 404 and a 422 repeat until something of the
// account is set right.
func statusIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusOK:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// get reads path with the key and decodes a 200 answer into output. status is 0 when Teachable gave
// none. The error is set only when the context ended.
func (a *Adapter) get(ctx context.Context, key, path string, query url.Values, output any) (int, v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil)
	if err != nil {
		return 0, unavailable, errResponse
	}
	req.Header.Set("apiKey", key)
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return 0, unavailable, ctx.Err()
		}
	}
	return resp.StatusCode, statusIssue(resp.StatusCode), nil
}

func keyOf(credentials map[string]string) (string, bool) {
	key := strings.TrimSpace(credentials[keySetting])
	return key, key != ""
}

type user struct {
	ID      int64
	Name    string
	Email   string
	Role    string
	Courses []enrollment
}

type enrollment struct {
	CourseID    int64  `json:"course_id"`
	CourseName  string `json:"course_name"`
	EnrolledAt  string `json:"enrolled_at"`
	CompletedAt string `json:"completed_at"`
	Active      bool   `json:"is_active_enrollment"`
}

type userPage struct {
	Users []user
	Meta  struct {
		NumberOfPages int   `json:"number_of_pages"`
		HasMore       *bool `json:"has_more_results"`
	}
}

// bound reads the user that names the school: an id is of one school alone. One who is gone leaves
// the connection to be made again.
func (a *Adapter) bound(ctx context.Context, key, account string) (*user, v1.CheckIssue, error) {
	if !recordID.MatchString(account) {
		return nil, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	found := new(user)
	status, issue, err := a.get(ctx, key, "/v1/users/"+account, nil, found)
	switch {
	case err != nil:
		return nil, issue, err
	case status == http.StatusNotFound:
		return nil, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	case issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && strconv.FormatInt(found.ID, 10) != account:
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	return found, issue, nil
}

// owner picks the user to name the school by: its owner, when one is among the first users, or else
// the first user. The list may not tell a role, so each of the first users is then read.
func (a *Adapter) owner(ctx context.Context, key string, users []user) (int64, v1.CheckIssue, error) {
	isOwner := func(u user) bool { return strings.EqualFold(u.Role, "owner") }
	if at := slices.IndexFunc(users, isOwner); at >= 0 {
		return users[at].ID, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	for _, row := range users[:min(len(users), ownerReads)] {
		var found user
		_, issue, err := a.get(ctx, key, "/v1/users/"+strconv.FormatInt(row.ID, 10), nil, &found)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return 0, issue, err
		}
		if isOwner(found) {
			return row.ID, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
	return users[0].ID, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// CheckConnection names the school by a user of it, which stays the same when the key is replaced,
// as Teachable's API tells no id of the school itself.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	key, ok := keyOf(req.GetCredentials())
	if !ok {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	account := req.GetAccountId()
	if account != "" {
		_, issue, err := a.bound(ctx, key, account)
		if err != nil {
			return nil, err
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return unavailable(issue), nil
		}
	}
	var users userPage
	_, issue, err := a.get(ctx, key, "/v1/users", url.Values{"per": {strconv.Itoa(usersPageSize)}}, &users)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	if account == "" {
		if len(users.Users) == 0 || slices.ContainsFunc(users.Users, func(u user) bool { return u.ID <= 0 }) {
			return unavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED), nil
		}
		id, issue, err := a.owner(ctx, key, users.Users)
		if err != nil {
			return nil, err
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return unavailable(issue), nil
		}
		account = strconv.FormatInt(id, 10)
	}
	var transactions transactionPage
	_, issue, err = a.get(ctx, key, "/v1/transactions", url.Values{"per": {"1"}}, &transactions)
	if err != nil {
		return nil, err
	}
	stream := &v1.ResourceAccess{Id: transactionsStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		stream.Availability, stream.Issue = unavailable(issue).GetAccess(), issue
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account,
		ImportStreams: []*v1.ResourceAccess{{Id: usersStream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}, stream},
	}, nil
}

func unavailable(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue {
	case v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED,
		v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
