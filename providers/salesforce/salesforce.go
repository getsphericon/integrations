// Package salesforce imports the contacts and leads of a Salesforce organization.
package salesforce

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
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed salesforce.png
var logo string

const (
	ID              = "salesforce"
	SettingsVersion = 1

	domainSetting = "domain"
	keySetting    = "consumerKey"
	secretSetting = "consumerSecret"
	consentField  = "consentField"

	dataPath        = "/services/data/v66.0"
	maxResponseSize = 16 << 20

	consentSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"consentField":{"type":"string","title":"Consent checkbox","description":"The API name of your own checkbox that says the person agreed to marketing email, such as Marketing_Consent__c. It must be unchecked by default and not a formula. Clearing it later withdraws nothing: record a refusal as Email Opt Out. Leave it empty to import only who opted out of email.","maxLength":100}}}`
)

var (
	errResponse = errors.New("invalid Salesforce response")

	// domainName is a My Domain host. The secret goes to it, so no other host is taken.
	domainName     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(\.[a-z0-9][a-z0-9-]*)*\.my\.salesforce\.com$`)
	organizationID = regexp.MustCompile(`/id/(00D[a-zA-Z0-9]{12,15})/`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The secret and the token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	source := &v1.DataSourceDefinition{}
	for _, object := range objects {
		source.ImportStreams = append(source.ImportStreams, &v1.ImportStream{
			Id: object.stream, DisplayName: object.title, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour), ParametersSchemaJson: consentSchema,
		})
	}
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Salesforce", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryCRM()},
		DataSource:       source,
		Description:      "Import the contacts and leads of a Salesforce organization with their fields and email opt-outs.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/salesforce",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an external client app", Body: "In Salesforce Setup, open External Client App Manager and create an app with OAuth, the scope Manage user data via APIs (api) and the client credentials flow. In the app's policies, enable the client credentials flow too and choose the user it runs as."},
			{Title: "Give the user access", Body: "The user needs the API Enabled permission and read access to contacts, leads and the fields to import. Email Opt Out must be readable: without it an import stops, since it could miss who opted out."},
			{Title: "Choose what to import", Body: "Open the organization's contacts and leads and choose the fields to import. A converted lead goes on as a contact, so import both to learn of its later opt-out. If a checkbox records who agreed to marketing email, enter its API name. A person without a recorded consent is imported and receives no marketing email."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["domain","consumerKey","consumerSecret"],"properties":{"domain":{"type":"string","title":"My Domain","description":"The address that ends with .my.salesforce.com, such as example.my.salesforce.com, without https://. Find it in Salesforce Setup under My Domain.","maxLength":255},"consumerKey":{"type":"string","title":"Consumer key","description":"The key of the external client app. Find it in the app's OAuth settings.","minLength":1,"maxLength":512},"consumerSecret":{"type":"string","title":"Consumer secret","description":"The secret shown beside the consumer key.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// session is an access token of the user the app runs as.
type session struct {
	host, token, organization string
}

// open exchanges the app's key and secret for a token. An adapter keeps no state, so each call of the
// executor opens a session of its own.
func (a *Adapter) open(ctx context.Context, credentials map[string]string) (session, *v1.Issue, error) {
	host := strings.ToLower(strings.TrimSpace(credentials[domainSetting]))
	key, secret := credentials[keySetting], credentials[secretSetting]
	if !domainName.MatchString(host) || key == "" || secret == "" {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {key}, "client_secret": {secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/services/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		AccessToken string `json:"access_token"`
		Description string `json:"error_description"`
		ID, Error   string
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&answer)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || strings.Contains(answer.Description, "rate exceeded"):
		// Salesforce limits the logins of a user by the hour.
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	case answer.Error == "invalid_grant":
		// The app is known, but the flow is off or has no user to run as.
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	case answer.Error == "invalid_client_id" || answer.Error == "invalid_client":
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case resp.StatusCode != http.StatusOK:
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	organization := organizationID.FindStringSubmatch(answer.ID)
	if decodeErr != nil || answer.AccessToken == "" || organization == nil {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	return session{host: host, token: answer.AccessToken, organization: organization[1]}, nil, nil
}

// read sends one request of the session and decodes a successful answer into output.
func (a *Adapter) read(ctx context.Context, s session, method, path string, input, output any) (*v1.Issue, error) {
	unavailable := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return unavailable, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+s.host+dataPath+path, body)
	if err != nil {
		return unavailable, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if resp.StatusCode == http.StatusOK {
		if err := decoder.Decode(output); err != nil {
			return unavailable, errResponse
		}
		return nil, nil
	}
	var refusals []struct{ ErrorCode string }
	if decoder.Decode(&refusals) != nil || len(refusals) == 0 {
		return statusIssue(resp.StatusCode), nil
	}
	switch refusals[0].ErrorCode {
	case "REQUEST_LIMIT_EXCEEDED":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	case "INVALID_TYPE", "NOT_FOUND", "INSUFFICIENT_ACCESS":
		// Salesforce answers for an object the user may not read as for one that does not exist.
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	case "INVALID_FIELD":
		// So it does for a field, and the only one named without asking is the opt-out.
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	return statusIssue(resp.StatusCode), nil
}

func statusIssue(status int) *v1.Issue {
	switch status {
	case http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// CheckConnection names the organization by its ID, which stays the same when the app is replaced,
// and reads one record of each object with the field an import does not go without.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, issue, err := a.open(ctx, req.GetCredentials())
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.CheckConnectionResponse{Access: accessState(issue), Issue: issue}, nil
	}
	out := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.organization}
	for _, object := range objects {
		_, issue, err := a.query(ctx, s, "SELECT Id, "+modifiedField+", "+optOutField+" FROM "+object.name+" LIMIT 1")
		if err != nil {
			return nil, err
		}
		out.ImportStreams = append(out.ImportStreams, &v1.ResourceAccess{Id: object.stream, Availability: accessState(issue), Issue: issue})
	}
	return out, nil
}

func accessState(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	default:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
}
