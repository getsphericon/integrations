// Package salesforce imports the contacts and leads of a Salesforce organization, and what happens to its
// opportunities.
package salesforce

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/samber/lo"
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

	dataPath = "/services/data/v66.0"

	consentSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"consentField":{"type":"string","title":"Consent checkbox","description":"The API name of your own checkbox that says the person agreed to marketing email, such as Marketing_Consent__c. It must be unchecked by default and not a formula. Clearing it later withdraws nothing: record a refusal as Email Opt Out. Leave it empty to import only who opted out of email.","maxLength":100}}}`
)

var (
	errResponse = errors.New("invalid Salesforce response")

	// domainName is a My Domain host. The secret goes to it, so no other host is taken.
	domainName     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(\.[a-z0-9][a-z0-9-]*)*\.my\.salesforce\.com$`)
	organizationID = regexp.MustCompile(`/id/(00D[a-zA-Z0-9]{12,15})/`)
)

type Adapter struct {
	service *exchange.Service
	// pageOperations is maxOperations, but in a test.
	pageOperations int
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain)), pageOperations: maxOperations}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, ImportStreams: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	source := &v1.DataSourceDefinition{WonDeals: true}
	source.ImportStreams = lo.Map(objects, func(object object, _ int) *v1.ImportStream {
		return &v1.ImportStream{
			Id: object.stream, DisplayName: object.title, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour), ParametersSchemaJson: consentSchema,
		}
	})
	source.ImportStreams = append(source.ImportStreams, &v1.ImportStream{
		Id: opportunities.stream, DisplayName: opportunities.title, Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
		ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
	})
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Salesforce", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryCRM()},
		DataSource:       source,
		Description:      "Import the contacts and leads of a Salesforce organization with their fields and email opt-outs, and react when opportunities are created, change stage, or are won or lost.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/salesforce",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an external client app", Body: "In Salesforce Setup, open External Client App Manager and create an app with OAuth, the scope Manage user data via APIs (api) and the client credentials flow. In the app's policies, enable the client credentials flow too and choose the user it runs as."},
			{Title: "Give the user access", Body: "The user needs the API Enabled permission and read access to contacts, leads and the fields to import. Email Opt Out must be readable: without it an import stops, since it could miss who opted out. For opportunities it also needs read access to opportunities and their Amount and Stage fields, and sees only the opportunities that sharing shows it."},
			{Title: "Choose what to import", Body: "Open the organization's contacts and leads and choose the fields to import. A converted lead goes on as a contact, so import both to learn of its later opt-out. If a checkbox records who agreed to marketing email, enter its API name. A person without a recorded consent is imported and receives no marketing email."},
			{Title: "Follow opportunities", Body: "Turn on Opportunities. Their changes are read every hour from the stage history. An event is about the contact of the primary contact role, who needs an email address."},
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
	var token struct {
		AccessToken string `json:"access_token" exchange:"required"`
		ID          string `exchange:"required"`
	}
	request := a.service.Request(ctx).SetFormDataFromValues(form)
	answer, err := a.service.Do(request, http.MethodPost, "https://"+host+"/services/oauth2/token", &token)
	if err != nil || answer.Issue != nil {
		return session{}, answer.Issue, err
	}
	organization := organizationID.FindStringSubmatch(token.ID)
	if organization == nil {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	return session{host: host, token: token.AccessToken, organization: organization[1]}, nil, nil
}

// read sends one request of the session and decodes a successful answer into output.
func (a *Adapter) read(ctx context.Context, s session, method, path string, input, output any) (*v1.Issue, error) {
	request := a.service.Request(ctx).SetAuthToken(s.token)
	if input != nil {
		request.SetBody(input)
	}
	answer, err := a.service.Do(request, method, "https://"+s.host+dataPath+path, output)
	return answer.Issue, err
}

// explain reads the error code of a refusal: of the data API, a list of them, or of the token endpoint,
// an OAuth error.
func explain(answer exchange.Answer) *v1.Issue {
	if answer.Status < http.StatusMultipleChoices || answer.Status == http.StatusTooManyRequests {
		return nil
	}
	var refusals []struct{ ErrorCode string }
	var token struct {
		Error       string
		Description string `json:"error_description"`
	}
	// A body of the other shape leaves its values empty.
	_ = json.Unmarshal(answer.Body, &refusals)
	_ = json.Unmarshal(answer.Body, &token)
	var code string
	if len(refusals) > 0 {
		code = refusals[0].ErrorCode
	}
	switch {
	// Salesforce limits the logins of a user by the hour.
	case code == "REQUEST_LIMIT_EXCEEDED" || strings.Contains(token.Description, "rate exceeded"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	case code == "QUERY_TIMEOUT":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	// Salesforce answers for an object the user may not read as for one that does not exist.
	case code == "INVALID_TYPE" || code == "NOT_FOUND" || code == "INSUFFICIENT_ACCESS":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	// So it does for a field, and the only one named without asking is the opt-out. An invalid_grant is
	// of a known app whose flow is off or has no user to run as.
	case code == "INVALID_FIELD" || token.Error == "invalid_grant":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case token.Error == "invalid_client_id" || token.Error == "invalid_client":
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return nil
}

// CheckConnection names the organization by its ID, which stays the same when the app is replaced,
// and reads one record of each object with the field an import does not go without.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, issue, err := a.open(ctx, req.GetAccount().GetCredentials().GetValues())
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
	issue, err = a.checkOpportunities(ctx, s)
	if err != nil {
		return nil, err
	}
	out.ImportStreams = append(out.ImportStreams, &v1.ResourceAccess{Id: opportunities.stream, Availability: accessState(issue), Issue: issue})
	out.Permissions = []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_WON_DEALS_READ, Availability: accessState(issue)}}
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
