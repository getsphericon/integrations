// Package googleads keeps Customer Match lists of a Google Ads account in step with lists of people,
// through the Data Manager API, and reads what its campaigns spent, through the Google Ads API.
package googleads

import (
	"context"
	"crypto/rsa"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"
	"resty.dev/v3"
)

//go:embed googleads.png
var logo string

const (
	ID              = "google-ads"
	SettingsVersion = 1

	// tokenURL is Google's own. The token_uri of a pasted key is never used: whoever pastes a key would
	// choose the address the server calls.
	tokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // an address, no credential
	apiURL   = "https://datamanager.googleapis.com/v1/"
	scope    = "https://www.googleapis.com/auth/datamanager"

	customerSetting = "customerId"
	managerSetting  = "managerId"
	keySetting      = "serviceAccountKey"
	consentSetting  = "euConsent"
	consentGranted  = "granted"
)

var (
	errResponse = errors.New("invalid Google Ads response")
	// errMissing is an answer that what was named does not exist.
	errMissing = errors.New("google Ads has no such resource")

	customerID = regexp.MustCompile("^[0-9]{3}-?[0-9]{3}-?[0-9]{4}$")
)

type Adapter struct {
	service *exchange.Service
	// ads is the Google Ads API, which refuses in words of its own.
	ads *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{
		service: exchange.New(client, exchange.Explain(explain)),
		ads:     exchange.New(client, exchange.Explain(explainAds)),
	}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, AdAudiences: adapter, AdSpend: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Google Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryAdvertising()},
		AdAudiences:      &v1.AdAudienceDefinition{MinimumMembers: minimumMembers},
		AdSpend:          &v1.AdSpendDefinition{HistoryDays: historyDays, Permission: spendPermission},
		Description:      "Keep a Customer Match list of Google Ads in step with a segment, to reach these people with ads or to leave them out, and read what each campaign spent.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/google-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Make a service account", Body: "In a Google Cloud project of your own, enable the Data Manager API, create a service account, give it the Service Usage Consumer role and download a JSON key of it. A new organization may forbid such keys until its administrator allows them."},
			{Title: "Add it to Google Ads", Body: "In Google Ads, open Admin, Access and security, and add the email address of the service account with Standard access. Another administrator may have to approve it."},
			{Title: "To read what campaigns spent", Body: "In the same Google Cloud project, enable the Google Ads API and apply for Explorer access on its overview page: a new project reads test accounts only. Read only access in Google Ads is enough for this. Give the Customer ID of an account that runs ads, not of a manager account."},
			{Title: "Know what your account may do", Body: "Google lets an account with less than 90 days of history and USD 50,000 of lifetime spend use a list only to observe and to exclude, not to target ads."},
			{Title: "Have at least 100 people", Body: "A list of fewer than 100 people is not sent, and Google shows ads to a list once 100 of its people are active."},
			{Title: "Allow a day for processing", Body: "Google can take up to 24 hours to process a list, and the people who left it are removed only after that."},
			{Title: "Consent in the EEA, the United Kingdom and Switzerland", Body: "Google's EU user consent policy covers the people of the European Economic Area, the United Kingdom and Switzerland. Google does not process those of the European Economic Area unless you state that they consented to the use of their data for ads and to personalized ads. State it only when it is true."},
			{Title: "Tell people about it", Body: "Google's Customer Match policy asks you to say in your privacy policy that you share customer data, and to have consent where the law or Google's EU user consent policy requires it. By connecting the account you state that you accept Google's Customer Match terms: every list is sent as accepted."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"x-identity":["customerId"],"required":["customerId","serviceAccountKey"],"properties":{` +
			`"customerId":{"type":"string","title":"Customer ID","description":"The ID of the Google Ads account, shown at the top of Google Ads as 123-456-7890.","pattern":"^[0-9]{3}-?[0-9]{3}-?[0-9]{4}$"},` +
			`"managerId":{"type":"string","title":"Manager account ID","description":"Only when the service account was added to a manager account that holds this one: the ID of that manager account.","pattern":"^[0-9]{3}-?[0-9]{3}-?[0-9]{4}$"},` +
			`"serviceAccountKey":{"type":"string","title":"Service account key","description":"The whole text of the JSON key file of the service account, from Google Cloud, IAM, Service accounts, Keys. Connecting states that you accept Google's Customer Match terms.","minLength":1,"maxLength":16384,"writeOnly":true},` +
			`"euConsent":{"type":"string","title":"Consent of people in the EEA, the United Kingdom and Switzerland","description":"Google's consent policy covers these people, and Google does not process those of the European Economic Area without both consents. Choose the statement only if it is true.","default":"notStated","oneOf":[` +
			`{"const":"notStated","title":"State no consent"},` +
			`{"const":"granted","title":"I state that every person of the lists I send consented to the use of their data for ads and to personalized ads"}]}}}`,
	}
}

// refusal is an operation Google did not carry out.
type refusal struct{ issue *v1.Issue }

func (r *refusal) Error() string { return "google Ads refused: " + r.issue.GetKind().String() }

// Is takes refusals of one kind for the same.
func (r *refusal) Is(target error) bool {
	other, ok := target.(*refusal)
	return ok && other.issue.GetKind() == r.issue.GetKind()
}

var (
	invalidCredentials = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}
	permissionDenied   = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}
	setupRequired      = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}
	unavailable        = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
)

// issueIn takes a refusal out of err. What is missing where it was not expected is an account out of reach.
func issueIn(err error) (*v1.Issue, error) {
	if errors.Is(err, errMissing) {
		err = permissionDenied
	}
	if refused, ok := errors.AsType[*refusal](err); ok {
		return proto.CloneOf(refused.issue), nil
	}
	return nil, err
}

// account is the settings of one Google Ads account.
type account struct {
	customer, manager string
	email, keyID      string
	key               *rsa.PrivateKey
	consent           bool
}

func idOf(value string) (string, bool) {
	value = strings.TrimSpace(value)
	return strings.ReplaceAll(value, "-", ""), customerID.MatchString(value)
}

// accountOf reads the settings, and refuses those of another account than the one named, if one is.
func accountOf(settings map[string]string, named string) (*account, bool) {
	customer, ok := idOf(settings[customerSetting])
	if !ok || (named != "" && named != customer) {
		return nil, false
	}
	held := &account{customer: customer, consent: settings[consentSetting] == consentGranted}
	if manager := settings[managerSetting]; manager != "" {
		if held.manager, ok = idOf(manager); !ok {
			return nil, false
		}
	}
	// Nothing else of a key file is read.
	var file struct {
		Type         string `json:"type"`
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
	}
	if json.Unmarshal([]byte(settings[keySetting]), &file) != nil || file.Type != "service_account" ||
		!strings.Contains(file.ClientEmail, "@") || file.PrivateKeyID == "" {
		return nil, false
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(file.PrivateKey))
	if err != nil {
		return nil, false
	}
	held.email, held.keyID, held.key = file.ClientEmail, file.PrivateKeyID, key
	return held, true
}

// session is one operation on an account, with a token of its own.
type session struct {
	*Adapter
	*account
	token string
	// now is Google's time when it gave the token, zero when its answer named none. The times of the members
	// of a list are Google's, so no time of this machine is compared with them.
	now time.Time
}

// open exchanges a signed statement of the service account for a token.
func (a *Adapter) open(ctx context.Context, held *account, scopes string) (*session, error) {
	now := time.Now()
	statement := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": held.email, "scope": scopes, "aud": tokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	statement.Header["kid"] = held.keyID
	signed, err := statement.SignedString(held.key)
	if err != nil {
		return nil, invalidCredentials
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed}}
	var token struct {
		AccessToken string `json:"access_token" exchange:"required"`
	}
	answer, err := a.send(a.service.Request(ctx).SetFormDataFromValues(form), http.MethodPost, tokenURL, &token)
	switch {
	// The token address answers 400 to a key or statement it does not take.
	case answer.Status == http.StatusBadRequest:
		return nil, invalidCredentials
	case err != nil:
		return nil, err
	}
	at, err := http.ParseTime(answer.Header.Get("Date"))
	if err != nil {
		at = time.Time{}
	}
	return &session{Adapter: a, account: held, token: token.AccessToken, now: at.UTC()}, nil
}

var (
	// setupReasons say that something is to be done at Google Ads first.
	setupReasons = []string{
		"SERVICE_DISABLED", "TERMS_AND_CONDITIONS_NOT_SIGNED", "ADVERTISER_NOT_ALLOWLISTED_FOR_UPLOADED_DATA",
		"USER_LIST_TYPE_NOT_SUPPORTED_FOR_ACCOUNT", "DISPLAY_NAME_ALREADY_USED",
	}
	// missingReasons say that what was named is gone. A status of 404 alone does not: an address that is
	// wrong answers it too.
	missingReasons = []string{"NOT_FOUND", "INVALID_USER_LIST_ID", "REQUEST_TOO_OLD"}
)

// reasonsOf reads the reasons of a refusal only, since its text can repeat the request. The token address
// names its error by a string, which leaves none.
func reasonsOf(body []byte) []string {
	var refused struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				Reason     string `json:"reason"`
				Violations []struct {
					Reason string `json:"reason"`
				} `json:"fieldViolations"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &refused) != nil {
		return nil
	}
	reasons := []string{refused.Error.Status}
	for _, detail := range refused.Error.Details {
		reasons = append(reasons, detail.Reason)
		for _, violation := range detail.Violations {
			reasons = append(reasons, violation.Reason)
		}
	}
	return reasons
}

func named(reasons []string, wanted ...string) bool {
	return slices.ContainsFunc(reasons, func(reason string) bool { return slices.Contains(wanted, reason) })
}

// explain reads what Google says beside the status.
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status >= 200 && answer.Status < 300 {
		return nil
	}
	reasons := reasonsOf(answer.Body)
	switch {
	case named(reasons, setupReasons...):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	// Our clock plays no part in the time of a removal, so Google's refusal of it passes.
	// A conflict is Google's ABORTED, to be tried again (https://cloud.google.com/apis/design/errors).
	case answer.Status == http.StatusBadRequest && named(reasons, "INVALID_REMOVE_AS_OF_TIME"), answer.Status == http.StatusConflict:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	// What Google refuses for no reason known here, such as the deletion of a list in use, it refuses until
	// someone changes something.
	case answer.Status == http.StatusBadRequest:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

// send sends one request and decodes a successful answer into output. What Google did not do is a
// refusal, or errMissing.
func (a *Adapter) send(request *resty.Request, method, address string, output any) (exchange.Answer, error) {
	answer, err := a.service.Do(request, method, address, output)
	if err != nil || answer.Issue == nil {
		return answer, err
	}
	if reasons := reasonsOf(answer.Body); named(reasons, missingReasons...) && !named(reasons, setupReasons...) {
		return answer, errMissing
	}
	return answer, &refusal{answer.Issue}
}

// call sends one request to the Data Manager API, at path below apiURL.
func (s *session) call(ctx context.Context, method, path string, query url.Values, body, output any) error {
	request := s.service.Request(ctx).SetAuthToken(s.token).SetQueryParamsFromValues(query)
	if body != nil {
		request.SetBody(body)
	}
	if s.manager != "" && strings.HasPrefix(path, "accountTypes/") {
		request.SetHeader("Login-Account", accountName(s.manager))
	}
	_, err := s.send(request, method, apiURL+path, output)
	return err
}

func accountName(id string) string { return "accountTypes/GOOGLE_ADS/accounts/" + id }

// CheckConnection lists one user list, and asks for one figure of spend, which an account may refuse and keep
// its audiences. The account is named by its customer ID.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	held, ok := accountOf(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return report(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	open, err := a.open(ctx, held, scope+" "+adsScope)
	if err == nil {
		var page userLists
		err = open.call(ctx, http.MethodGet, open.lists(), url.Values{"pageSize": {"1"}}, nil, &page)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	issue, err := issueIn(err)
	if err != nil {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	if issue != nil {
		return report(issue), nil
	}
	reads := open.readsSpend(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: held.customer,
		Permissions: []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_AD_SPEND_READ, Availability: reads}},
	}, nil
}

// report is the answer of a check that failed.
func report(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
