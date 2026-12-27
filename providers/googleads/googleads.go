// Package googleads keeps Customer Match lists of a Google Ads account in step with lists of people,
// through the Data Manager API.
package googleads

import (
	"bytes"
	"context"
	"crypto/rsa"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/golang-jwt/jwt/v5"
)

//go:embed googleads.png
var logo string

const (
	ID              = "google-ads"
	SettingsVersion = 1

	// tokenURL is Google's own. The token_uri of a pasted key is never used: whoever pastes a key would
	// choose the address the server calls.
	tokenURL        = "https://oauth2.googleapis.com/token" //nolint:gosec // an address, no credential
	apiURL          = "https://datamanager.googleapis.com/v1/"
	scope           = "https://www.googleapis.com/auth/datamanager"
	maxResponseSize = 4 << 20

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
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The key's signature, the token and the hashes must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Google Ads", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryAdvertising()},
		AdAudiences:      &v1.AdAudienceDefinition{MinimumMembers: minimumMembers},
		Description:      "Keep a Customer Match list of Google Ads in step with a segment, to reach these people with ads or to leave them out.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/google-ads",
		SetupSections: []*v1.SetupSection{
			{Title: "Make a service account", Body: "In a Google Cloud project of your own, enable the Data Manager API, create a service account, give it the Service Usage Consumer role and download a JSON key of it. A new organization may forbid such keys until its administrator allows them."},
			{Title: "Add it to Google Ads", Body: "In Google Ads, open Admin, Access and security, and add the email address of the service account with Standard access. Another administrator may have to approve it."},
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

var (
	invalidCredentials = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}
	permissionDenied   = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}
	setupRequired      = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}
	throttled          = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}}
	unavailable        = &refusal{&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
)

// issueIn takes a refusal out of err. What is missing where it was not expected is an account out of reach.
func issueIn(err error) (*v1.Issue, error) {
	if errors.Is(err, errMissing) {
		err = permissionDenied
	}
	if refused, ok := errors.AsType[*refusal](err); ok {
		return refused.issue, nil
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
func (a *Adapter) open(ctx context.Context, held *account) (*session, error) {
	now := time.Now()
	statement := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": held.email, "scope": scope, "aud": tokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	statement.Header["kid"] = held.keyID
	signed, err := statement.SignedString(held.key)
	if err != nil {
		return nil, invalidCredentials
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errResponse
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	status, header, _, err := a.send(req, &answer)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusBadRequest || status == http.StatusUnauthorized:
		return nil, invalidCredentials
	case status == http.StatusForbidden:
		return nil, permissionDenied
	case status == http.StatusTooManyRequests:
		return nil, throttled
	case status != http.StatusOK:
		return nil, unavailable
	case answer.AccessToken == "":
		return nil, errResponse
	}
	at, err := http.ParseTime(header.Get("Date"))
	if err != nil {
		at = time.Time{}
	}
	return &session{Adapter: a, account: held, token: answer.AccessToken, now: at.UTC()}, nil
}

// send sends one request and decodes a successful answer into output. Of a refusal it reads the reasons
// only, since its text can repeat the request.
func (a *Adapter) send(req *http.Request, output any) (status int, header http.Header, reasons []string, err error) {
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		if ended := req.Context().Err(); ended != nil {
			return 0, nil, nil, ended
		}
		return 0, nil, nil, unavailable
	}
	defer func() { _ = resp.Body.Close() }()
	body := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if resp.StatusCode == http.StatusOK {
		if body.Decode(output) != nil {
			return resp.StatusCode, resp.Header, nil, errResponse
		}
		return resp.StatusCode, resp.Header, nil, nil
	}
	var refused struct {
		Error json.RawMessage `json:"error"`
	}
	var detailed struct {
		Status  string `json:"status"`
		Details []struct {
			Reason     string `json:"reason"`
			Violations []struct {
				Reason string `json:"reason"`
			} `json:"fieldViolations"`
		} `json:"details"`
	}
	// The token address names its error by a string, which leaves no reasons.
	if body.Decode(&refused) == nil && json.Unmarshal(refused.Error, &detailed) == nil {
		reasons = append(reasons, detailed.Status)
		for _, detail := range detailed.Details {
			reasons = append(reasons, detail.Reason)
			for _, violation := range detail.Violations {
				reasons = append(reasons, violation.Reason)
			}
		}
	}
	return resp.StatusCode, resp.Header, reasons, nil
}

// refusalOf is why Google did not carry out a call of its API. A status of 404 alone does not say that
// something is gone: an address that is wrong answers it too.
func refusalOf(status int, reasons []string) error {
	named := func(wanted ...string) bool {
		return slices.ContainsFunc(reasons, func(reason string) bool { return slices.Contains(wanted, reason) })
	}
	switch {
	case named("SERVICE_DISABLED", "TERMS_AND_CONDITIONS_NOT_SIGNED", "ADVERTISER_NOT_ALLOWLISTED_FOR_UPLOADED_DATA",
		"USER_LIST_TYPE_NOT_SUPPORTED_FOR_ACCOUNT", "DISPLAY_NAME_ALREADY_USED"):
		return setupRequired
	case named("NOT_FOUND", "INVALID_USER_LIST_ID", "REQUEST_TOO_OLD"):
		return errMissing
	case status == http.StatusUnauthorized:
		return invalidCredentials
	case status == http.StatusForbidden:
		return permissionDenied
	case status == http.StatusTooManyRequests:
		return throttled
	// Our clock plays no part in the time of a removal, so Google's refusal of it passes.
	case status == http.StatusBadRequest && !named("INVALID_REMOVE_AS_OF_TIME"):
		// What Google refuses for no reason known here, it refuses until someone changes something.
		return setupRequired
	default:
		return unavailable
	}
}

// call sends one request to the Data Manager API, at path below apiURL.
func (s *session) call(ctx context.Context, method, path string, query url.Values, body, output any) error {
	target := apiURL + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return errResponse
		}
		content = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, content)
	if err != nil {
		return errResponse
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if s.manager != "" && strings.HasPrefix(path, "accountTypes/") {
		req.Header.Set("Login-Account", accountName(s.manager))
	}
	status, _, reasons, err := s.send(req, output)
	if err != nil || status == http.StatusOK {
		return err
	}
	return refusalOf(status, reasons)
}

func accountName(id string) string { return "accountTypes/GOOGLE_ADS/accounts/" + id }

// CheckConnection lists one user list. The account is named by its customer ID: this API tells no name.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	held, ok := accountOf(req.GetCredentials(), req.GetAccountId())
	if !ok {
		return report(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	open, err := a.open(ctx, held)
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
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: held.customer}, nil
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
