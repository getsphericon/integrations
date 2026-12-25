// Package kajabi imports the contacts of a Kajabi site and receives its purchases, payments and
// course events through webhooks it creates.
package kajabi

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
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed kajabi.png
var logo string

const (
	ID              = "kajabi"
	SettingsVersion = 1

	contactsStream  = "contacts"
	clientSetting   = "clientId"
	secretSetting   = "clientSecret"
	siteSetting     = "siteId"
	webhookToken    = "webhookToken"
	activityTopic   = "activity"
	tokenParameter  = "token"
	origin          = "https://api.kajabi.com"
	maxResponseSize = 8 << 20
	// A listing is read this many pages at most, so an answer that never ends does not hold a call.
	maxPages = 40
)

var (
	errResponse = errors.New("invalid Kajabi response")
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
	// The client secret and the token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Kajabi", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on the subscription creates the webhooks in Kajabi with a token in their address and saves it. Leave this empty.","minLength":1,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: activityTopic, DisplayName: "Purchases and courses"}},
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			}},
		},
		Description:      "Import the contacts of a Kajabi site and react to purchases, payments and courses started or completed.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/kajabi",
		SetupSections: []*v1.SetupSection{
			{Title: "Copy the account owner's API key", Body: "In Kajabi, open Settings, Public API. Under User API Keys, copy the Client ID and the Client Secret of the key named after the account owner, which shows the scope owner. A key made with Create User API Key cannot create webhooks. The Public API needs a plan or an add-on that includes it."},
			{Title: "Choose the site", Body: "When the account has one site, leave the site ID empty. When it has several, enter the ID of the site to connect: it is the number in the address of the site's admin pages. One connection covers one site."},
			{Title: "Choose what to import", Body: "Contacts with an email address or a phone number are imported. A contact Kajabi shows as subscribed is imported as subscribed; no other consent is imported."},
			{Title: "Receive purchases and course events", Body: "Turn on the subscription. It creates the webhooks in Kajabi, and turning it off removes them. Kajabi does not retry a delivery that fails, so an event sent while the address is unreachable is lost."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["clientId","clientSecret"],"properties":{` +
			`"clientId":{"type":"string","title":"Client ID","description":"The Client ID of the account owner's API key, in Kajabi under Settings, Public API.","minLength":1,"maxLength":256},` +
			`"clientSecret":{"type":"string","title":"Client Secret","description":"The Client Secret of the same key.","minLength":1,"maxLength":512,"writeOnly":true},` +
			`"siteId":{"type":"string","title":"Site ID","description":"Needed only when the account has several sites.","pattern":"^[0-9]{0,19}$"}}}`,
	}
}

// statusIssue reads the status of an answer. A 400, a 404 and a 422 repeat until something of the
// account is set right.
func statusIssue(status int) v1.CheckIssue {
	switch {
	case status == http.StatusOK || status == http.StatusCreated || status == http.StatusNoContent:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case status == http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case status == http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnprocessableEntity:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// authorize exchanges the key for a token by the client credentials grant.
func (a *Adapter) authorize(ctx context.Context, credentials map[string]string) (string, v1.CheckIssue, error) {
	id, secret := strings.TrimSpace(credentials[clientSetting]), strings.TrimSpace(credentials[secretSetting])
	if id == "" || secret == "" {
		return "", v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret}}
	var answer struct {
		Token string `json:"access_token"`
	}
	status, err := a.do(ctx, "", http.MethodPost, "/v1/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), &answer)
	switch {
	case err != nil:
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, err
	// A refusal of the grant is one of the key.
	case status == http.StatusBadRequest:
		return "", v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == 0:
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	case status != http.StatusOK:
		return "", statusIssue(status), nil
	case answer.Token == "":
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	return answer.Token, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (a *Adapter) get(ctx context.Context, token, path string, query url.Values, output any) (int, error) {
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	return a.do(ctx, token, http.MethodGet, path, "", nil, output)
}

func (a *Adapter) send(ctx context.Context, token, method, path string, input any) (int, error) {
	if input == nil {
		return a.do(ctx, token, method, path, "", nil, nil)
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return 0, errResponse
	}
	return a.do(ctx, token, method, path, "application/vnd.api+json", bytes.NewReader(payload), nil)
}

// do sends one request and decodes a 200 answer into output. status is 0 when Kajabi gave none.
func (a *Adapter) do(ctx context.Context, token, method, path, contentType string, body io.Reader, output any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return 0, errResponse
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && output != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			// What is not JSON may pass, so it is not an answer to keep.
			return 0, ctx.Err()
		}
	}
	return resp.StatusCode, nil
}

// read gets a JSON:API document. An answer that did not arrive whole is a temporary issue.
func (a *Adapter) read(ctx context.Context, token, path string, query url.Values, output any) (int, v1.CheckIssue, error) {
	status, err := a.get(ctx, token, path, query, output)
	if err != nil {
		return 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, err
	}
	return status, statusIssue(status), nil
}

type resource struct {
	ID            string
	Type          string
	Attributes    json.RawMessage
	Relationships map[string]struct{ Data json.RawMessage }
}

// related is the id of a relationship to one record, empty when there is none.
func (r resource) related(name string) string {
	var one struct{ ID string }
	if json.Unmarshal(r.Relationships[name].Data, &one) != nil {
		return ""
	}
	return one.ID
}

// relatedMany are the ids of a relationship to several records.
func (r resource) relatedMany(name string) []string {
	var many []struct{ ID string }
	if json.Unmarshal(r.Relationships[name].Data, &many) != nil {
		return nil
	}
	ids := make([]string, 0, len(many))
	for _, one := range many {
		if recordID.MatchString(one.ID) {
			ids = append(ids, one.ID)
		}
	}
	return ids
}

func (r resource) attributes(output any) error {
	if len(r.Attributes) == 0 {
		return errResponse
	}
	if err := json.Unmarshal(r.Attributes, output); err != nil {
		return errResponse
	}
	return nil
}

type document struct{ Data resource }

type listing struct {
	Data  []resource
	Links struct{ Next string }
}

func pageQuery(number, size int) url.Values {
	return url.Values{"page[number]": {strconv.Itoa(number)}, "page[size]": {strconv.Itoa(size)}}
}

func moment(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at.UTC(), err == nil
}
