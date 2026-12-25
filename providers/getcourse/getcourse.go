// Package getcourse imports the users and paid orders of a GetCourse account through its Export API.
package getcourse

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed getcourse.png
var logo string

const (
	ID              = "getcourse"
	SettingsVersion = 1

	usersStream    = "users"
	ordersStream   = "orders"
	accountSetting = "account"
	keySetting     = "apiKey"
	domain         = ".getcourse.ru"
	// An export comes whole in one answer. One past this, or past the time to download it, is asked for
	// again in halves of its dates. A caller gives a page 15 seconds.
	maxResponseSize = 12 << 20
	downloadTime    = 10 * time.Second
)

var (
	errResponse = errors.New("invalid GetCourse response")
	errTooLarge = errors.New("the GetCourse export is too large")
	// The account's name is the label of its host, so it can name nothing outside the service.
	accountName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

type Adapter struct {
	client   http.Client
	download time.Duration
	// look says whether a call asks after an export that has been building for long.
	look func() bool
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy, download: downloadTime, look: func() bool { return rand.IntN(slowLooks) == 0 }}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "GetCourse", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{
				{Id: usersStream, DisplayName: "Users", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"}},
				{
					Id: ordersStream, DisplayName: "Paid orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"},
					// Every read of the changes spends at least two of the account's 100 export requests in two hours.
					ReadsChanges: true, ReconcileInterval: durationpb.New(6 * time.Hour),
				},
			},
		},
		Description:      "Import the users and paid orders of a GetCourse account and keep the orders up to date.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/getcourse",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a secret key", Body: "In your account, open the account settings, API, and create a secret key. The API needs a paid plan."},
			{Title: "Enter the account name", Body: "It is the first part of your account's address: example-school for example-school.getcourse.ru. An account that sends this address on to a domain of its own cannot be connected."},
			{Title: "Allow for the request limit", Body: "GetCourse takes 100 export requests in two hours from the whole account and builds one export at a time. An import can use all of them and hold up your other tools that export through the API until the two hours pass."},
			{Title: "A refund is not seen", Body: "GetCourse's export tells no refund, so a refunded order stays at its full revenue unless the order is cancelled."},
			{Title: "No marketing consent", Body: "GetCourse's export tells no marketing consent or opt-out, so imported people receive no marketing email until you record one."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["account","apiKey"],"properties":{"account":{"type":"string","title":"Account name","description":"The part of your account's address before .getcourse.ru.","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"},"apiKey":{"type":"string","title":"Secret key","description":"The secret key of the account's API, from the account settings, API.","minLength":1,"maxLength":1024,"writeOnly":true}}}`,
	}
}

type account struct{ name, key string }

func accountOf(credentials map[string]string) (account, v1.CheckIssue) {
	found := account{name: strings.TrimSpace(credentials[accountSetting]), key: strings.TrimSpace(credentials[keySetting])}
	switch {
	case !accountName.MatchString(found.name):
		return account{}, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case found.key == "":
		return account{}, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
}

// flag is GetCourse's truth, written as a boolean or as a word.
type flag bool

func (f *flag) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `true`, `"true"`, `1`, `"1"`:
		*f = true
	}
	return nil
}

// answer is the envelope of every reply.
type answer struct {
	Success flag
	Code    any    `json:"error_code"`
	Message string `json:"error_message"`
	Error   any
	Info    json.RawMessage
}

// The codes of a refusal. Only 903 is in GetCourse's documentation; the others are what its clients
// read of a refused key and of an export that is busy or not ready.
const (
	codeKey      = "901"
	codeLimit    = "903"
	codeBusy     = "905"
	codeNotReady = "909"
)

func (a answer) code() string {
	switch code := a.Code.(type) {
	case float64:
		raw, _ := json.Marshal(code)
		return string(raw)
	case string:
		return code
	}
	return ""
}

func (a answer) says(phrases ...string) bool {
	text, _ := a.Error.(string)
	text = strings.ToLower(a.Message + " " + text)
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// empty tells that the filters of an export match nothing, which GetCourse answers as a failure.
func (a answer) empty() bool {
	return !bool(a.Success) && a.says("попробуйте другой фильтр")
}

// issue is what a refusal says of the account or of the service.
func (a answer) issue() v1.CheckIssue {
	switch {
	case bool(a.Success):
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case a.code() == codeLimit || a.code() == codeBusy || a.code() == codeNotReady:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	case a.code() == codeKey || a.says("неавторизованное", "unauthorized"):
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case a.says("действие запрещено"):
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// call sends one request to the account's API and decodes its envelope. The key travels in the query
// or the body, so a transport error, which quotes the address, is not passed on.
func (a *Adapter) call(ctx context.Context, to account, method, path string, query url.Values) (answer, v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	if query == nil {
		query = url.Values{}
	}
	query.Set("key", to.key)
	address, body := "https://"+to.name+domain+"/pl/api/account/"+path, ""
	if method == http.MethodGet {
		address += "?" + query.Encode()
	} else {
		body = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		return answer{}, unavailable, errResponse
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return answer{}, unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; {
	case status == http.StatusOK:
	case status == http.StatusUnauthorized:
		return answer{}, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return answer{}, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusTooManyRequests:
		return answer{}, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	// An address sent on to the account's own domain, or an account that is not there.
	case status == http.StatusNotFound || status >= 300 && status < 400:
		return answer{}, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	default:
		return answer{}, unavailable, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return answer{}, unavailable, ctx.Err()
	}
	if len(raw) > maxResponseSize {
		return answer{}, unavailable, errTooLarge
	}
	var out answer
	if json.Unmarshal(raw, &out) != nil {
		return answer{}, unavailable, errResponse
	}
	return out, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// CheckConnection reads the list of the account's additional fields, which builds no export. The
// account is named by its address.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	to, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	if req.GetAccountId() != "" && req.GetAccountId() != to.name {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED), nil
	}
	reply, issue, err := a.call(ctx, to, http.MethodPost, "fields", url.Values{"action": {"get"}})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return unavailable(v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE), nil
	}
	if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		issue = reply.issue()
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	out := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: to.name}
	for _, stream := range a.Manifest().GetDataSource().GetImportStreams() {
		out.ImportStreams = append(out.ImportStreams, &v1.ResourceAccess{Id: stream.GetId(), Availability: v1.CheckState_CHECK_STATE_AVAILABLE})
	}
	return out, nil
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
