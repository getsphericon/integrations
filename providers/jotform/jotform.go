// Package jotform receives the submissions of the forms of a Jotform account and imports the past
// ones.
package jotform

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
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed jotform.png
var logo string

const (
	ID              = "jotform"
	SettingsVersion = 1

	submissionsTopic  = "submissions"
	submissionsStream = "submissions"
	keySetting        = "apiKey"
	regionSetting     = "region"
	secretSetting     = "webhookToken"
	formsParameter    = "formIds"

	maxResponseSize = 32 << 20
)

// hosts are the API of each region a Jotform account can keep its data in. An Enterprise account has a
// host of its own and is not connected.
var hosts = map[string]string{"us": "api.jotform.com", "eu": "eu-api.jotform.com", "hipaa": "hipaa-api.jotform.com"}

var (
	errResponse = errors.New("invalid Jotform response")
	objectID    = regexp.MustCompile(`^[0-9]{1,32}$`)
)

const formsSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to read, separated by commas, at most 20. A form's ID is the number at the end of its link.","pattern":"^[0-9]{1,32}( *, *[0-9]{1,32}){0,19}$"}}}`

// topicSchema takes fewer forms than the import: one call lists and writes the webhooks of each.
const topicSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["formIds"],"properties":{"formIds":{"type":"string","title":"Form IDs","description":"The forms to receive, separated by commas, at most 10. A form's ID is the number at the end of its link.","pattern":"^[0-9]{1,32}( *, *[0-9]{1,32}){0,9}$"}}}`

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
		ProviderId: ID, DisplayName: "Jotform", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryForms()},
		// The body is multipart, and the header names its boundary.
		RequestHeaders: []string{"Content-Type"},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on Form submissions adds a token of its own to the webhook's address and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: submissionsTopic, DisplayName: "Form submissions", ParametersSchemaJson: topicSchema}},
			ImportStreams: []*v1.ImportStream{{
				Id: submissionsStream, DisplayName: "Past submissions", Reader: v1.ImportReader_IMPORT_READER_EVENTS,
				SyncModes: []string{"backfill"}, ParametersSchemaJson: formsSchema,
			}},
		},
		Description:      "Receive the submissions of your Jotform forms as they are sent, and import the past ones.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/jotform",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Jotform, open My Account, API, and create a key with Full Access, which creating webhooks takes. Choose the region your account keeps its data in: European Union for an account in EU Safe mode, HIPAA for a HIPAA account. From a HIPAA account no answers are reported."},
			{Title: "Ask for the email address", Body: "A form needs an Email field, and a submission one address, the person's own. A submission with no address or with several different ones is ignored."},
			{Title: "No marketing consent", Body: "A submission records no consent, whatever the form asks: Jotform does not tell what the person was shown. A person receives no marketing email until you record their consent."},
			{Title: "Receive submissions", Body: "List the IDs of your forms, at most 10, and turn on Form submissions. The webhooks are created in Jotform for you. Jotform limits API calls per day by plan, and each submission received takes three."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A Jotform API key with Full Access. Create it in Jotform under My Account, API.","minLength":1,"maxLength":512,"writeOnly":true},"region":{"type":"string","title":"Region","description":"Where your Jotform account keeps its data.","default":"us","oneOf":[{"const":"us","title":"Standard (api.jotform.com)"},{"const":"eu","title":"European Union (eu-api.jotform.com)"},{"const":"hipaa","title":"HIPAA (hipaa-api.jotform.com)"}]}}}`,
	}
}

// account is what a request to Jotform is made with.
type account struct{ region, key string }

func accountOf(credentials map[string]string) (account, v1.CheckIssue) {
	acc := account{region: credentials[regionSetting], key: credentials[keySetting]}
	if acc.region == "" {
		acc.region = "us"
	}
	switch {
	case hosts[acc.region] == "":
		return acc, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case acc.key == "":
		return acc, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return acc, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
}

// call sends one request and decodes the content of a successful answer into output. The issue says why
// Jotform refused it or gave no answer. A refusal's message can repeat the request: it is read only
// for whether the day's calls are spent.
func (a *Adapter) call(ctx context.Context, acc account, method, path string, form url.Values, output any) (int, v1.CheckIssue, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+hosts[acc.region]+path, body)
	if err != nil {
		return 0, 0, errResponse
	}
	req.Header.Set("APIKEY", acc.key)
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	reader := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	status := resp.StatusCode
	// An account in EU Safe mode is sent on to its own host, by the status or by the answer's code.
	if status == http.StatusMovedPermanently {
		return status, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	}
	if status >= 200 && status < 300 {
		var envelope struct {
			Code    json.RawMessage `json:"responseCode"`
			Content json.RawMessage
		}
		decoded := reader.Decode(&envelope)
		if strings.Trim(string(envelope.Code), `"`) == "301" {
			return status, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
		}
		if output != nil && (decoded != nil || json.Unmarshal(envelope.Content, output) != nil) {
			return status, 0, errResponse
		}
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	var refusal struct{ Message string }
	// An answer without a message is judged by its status alone.
	_ = reader.Decode(&refusal)
	switch {
	case status == http.StatusTooManyRequests, strings.Contains(refusal.Message, "API-Limit"):
		return status, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	case status == http.StatusUnauthorized:
		return status, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return status, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusBadRequest, status == http.StatusPaymentRequired, status == http.StatusNotFound:
		return status, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	default:
		return status, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
}

// user is the account of the key, by the name Connections know it by.
func (a *Adapter) user(ctx context.Context, acc account) (string, v1.CheckIssue, error) {
	var user struct{ Username string }
	_, issue, err := a.call(ctx, acc, http.MethodGet, "/user", nil, &user)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return "", issue, err
	}
	if user.Username == "" {
		return "", 0, errResponse
	}
	return acc.region + ":" + user.Username, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

type formInfo struct{ Username, Title string }

// form reads a form for the connected account. A form of the account's own names it; for any other, as
// one shared with it, the key is asked whose it is.
func (a *Adapter) form(ctx context.Context, acc account, connected, id string) (formInfo, int, v1.CheckIssue, error) {
	var found formInfo
	status, issue, err := a.call(ctx, acc, http.MethodGet, "/form/"+id, nil, &found)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || acc.region+":"+found.Username == connected {
		return found, status, issue, err
	}
	owner, issue, err := a.user(ctx, acc)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && owner != connected {
		issue = v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return found, status, issue, err
}

// formIssue reads a refusal of a request for one form. Jotform refuses a form that is not the key's as
// it refuses a wrong key, so the key is asked whose it is: a good one leaves the form to set right.
func (a *Adapter) formIssue(ctx context.Context, acc account, connected string, status int, issue v1.CheckIssue) (v1.CheckIssue, error) {
	if status != http.StatusUnauthorized || issue != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
		return issue, nil
	}
	owner, userIssue, err := a.user(ctx, acc)
	switch {
	case err != nil || userIssue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return userIssue, err
	case owner != connected:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
}

// CheckConnection names the user of the key in its region, which stays the same when the key is
// replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		state := v1.CheckState_CHECK_STATE_UNAVAILABLE
		if issue == v1.CheckIssue_CHECK_ISSUE_THROTTLED || issue == v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE {
			state = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}
	}
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	owner, issue, err := a.user(ctx, acc)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	_, issue, err = a.call(ctx, acc, http.MethodGet, "/user/forms?limit=1", nil, nil)
	if err != nil {
		// A slow read of the forms leaves only them unknown.
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	topic := &v1.ResourceAccess{Id: submissionsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE, Issue: issue}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		topic.Availability = refused(issue).Access
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: owner, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}

func formIDs(parameter string) []string {
	var ids []string
	for part := range strings.SplitSeq(parameter, ",") {
		if id := strings.TrimSpace(part); objectID.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}
