// Package webflow receives the submissions of the forms of a Webflow site and imports the past ones.
package webflow

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed webflow.png
var logo string

const (
	ID              = "webflow"
	SettingsVersion = 1

	submissionsTopic  = "submissions"
	submissionsStream = "submissions"
	tokenSetting      = "siteToken"
	secretSetting     = "webhookSecret"
	webhookSetting    = "webhookId"

	baseURL         = "https://api.webflow.com/v2"
	maxResponseSize = 16 << 20
	signatureHeader = "x-webflow-signature"
	timestampHeader = "x-webflow-timestamp"
)

var (
	errResponse = errors.New("invalid Webflow response")
	objectID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The site token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Webflow", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryForms()},
		RequestHeaders: []string{signatureHeader, timestampHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"Turning on Form submissions creates the webhook in Webflow and saves its secret. Leave this empty.","minLength":1,"maxLength":128,"writeOnly":true},"webhookId":{"type":"string","title":"Webhook ID","description":"Saved with the secret. Leave this empty.","maxLength":64}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: submissionsTopic, DisplayName: "Form submissions"}},
			ImportStreams: []*v1.ImportStream{{
				Id: submissionsStream, DisplayName: "Past submissions", Reader: v1.ImportReader_IMPORT_READER_EVENTS,
				SyncModes: []string{"backfill"},
			}},
		},
		Description:      "Receive the submissions of the forms on your Webflow site as they are sent, and import the past ones.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/webflow",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a site token", Body: "In Webflow, open the site's settings, Apps & integrations, API access, and generate an API token with the scopes Forms: read and Sites: read and write. Only a site administrator can. The token is for this one site."},
			{Title: "Ask for the email address", Body: "A form needs an Email field, and a submission one address, the person's own. A submission with no address in an Email field, or with several different addresses, is ignored."},
			{Title: "No marketing consent", Body: "A submission records no consent, whatever the form asks: Webflow does not keep what the person was shown. A person receives no marketing email until you record their consent."},
			{Title: "Receive submissions", Body: "Publish the site and turn on Form submissions. One webhook for every form of the site is created in Webflow for you. Webflow turns off a webhook that keeps failing: turn the topic off and on again to replace it."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["siteToken"],"properties":{"siteToken":{"type":"string","title":"Site token","description":"An API token of the site. Create it in the site's settings under Apps & integrations.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request and decodes a successful answer into output. The issue says why Webflow
// refused it or gave no answer. Of a refusal only its code is read: the message can repeat the request.
func (a *Adapter) call(ctx context.Context, token, method, path string, input, output any) (int, *v1.Issue, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, nil, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return 0, nil, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	reader := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		if output != nil && reader.Decode(output) != nil {
			return status, nil, errResponse
		}
		return status, nil, nil
	case status == http.StatusUnauthorized:
		var refusal struct{ Code string }
		// An answer without a code is judged by its status alone.
		_ = reader.Decode(&refusal)
		if slices.Contains([]string{"missing_scopes", "insufficient_permissions"}, refusal.Code) {
			return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
		}
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case status == http.StatusForbidden:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	case status == http.StatusTooManyRequests:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	case status == http.StatusBadRequest, status == http.StatusPaymentRequired, status == http.StatusNotFound, status == http.StatusConflict:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	default:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
}

// site is call on a path under the connected site. A token of another site does not find it.
func (a *Adapter) site(ctx context.Context, token, site, method, path string, input, output any) (int, *v1.Issue, error) {
	status, issue, err := a.call(ctx, token, method, "/sites/"+site+path, input, output)
	if status == http.StatusNotFound {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return status, issue, err
}

// access are the token and the site a request is for.
func access(credentials map[string]string, site string) (string, *v1.Issue) {
	token := credentials[tokenSetting]
	if token == "" || !objectID.MatchString(site) {
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return token, nil
}

// CheckConnection names the site of the token, which stays the same when the token is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		state := v1.CheckState_CHECK_STATE_UNAVAILABLE
		if issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED || issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			state = v1.CheckState_CHECK_STATE_UNKNOWN
		}
		return &v1.CheckConnectionResponse{Access: state, Issue: issue}
	}
	token := req.GetCredentials()[tokenSetting]
	if token == "" {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	var list struct{ Sites []struct{ ID string } }
	_, issue, err := a.call(ctx, token, http.MethodGet, "/sites", nil, &list)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	var sites []string
	for _, site := range list.Sites {
		if objectID.MatchString(site.ID) {
			sites = append(sites, site.ID)
		}
	}
	var site string
	switch {
	case len(sites) == 0:
		return nil, errResponse
	case len(sites) == 1:
		site = sites[0]
	case slices.Contains(sites, req.GetAccountId()):
		site = req.GetAccountId()
	default:
		// A token of several sites is not a site token.
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	_, issue, err = a.site(ctx, token, site, http.MethodGet, "/forms?limit=1", nil, nil)
	if err != nil {
		// A slow read of the forms leaves only them unknown.
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	topic := &v1.ResourceAccess{Id: submissionsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE, Issue: issue}
	if issue != nil {
		topic.Availability = refused(issue).Access
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: site, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}
