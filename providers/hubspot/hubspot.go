// Package hubspot imports the contacts of a HubSpot account.
package hubspot

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed hubspot.png
var logo string

const (
	ID              = "hubspot"
	SettingsVersion = 1

	contactsStream   = "contacts"
	keySetting       = "serviceKey"
	subscriptionType = "subscriptionType"

	baseURL         = "https://api.hubapi.com"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid HubSpot response")

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The service key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "HubSpot", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
				ParametersSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"subscriptionType":{"type":"string","title":"Marketing subscription type","description":"The exact name of the HubSpot subscription type that means marketing email. Find it in HubSpot under Settings, Marketing, Email, Subscription types. Leave it empty to import only who opted out of all email.","maxLength":200}}}`,
			}},
		},
		Description:      "Import the contacts of a HubSpot account with their lifecycle stage, custom properties and email subscription.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/hubspot",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a service key", Body: "In HubSpot, open Development, Keys, Service keys and create a key with the scopes crm.objects.contacts.read and crm.schemas.contacts.read. Add communication_preferences.read to import who subscribed to marketing email."},
			{Title: "Choose what to import", Body: "Open the account's contacts and choose the fields to import. Name the subscription type that means marketing email. A contact without a recorded consent is imported and receives no marketing email."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["serviceKey"],"properties":{"serviceKey":{"type":"string","title":"Service key","description":"The key that reads this account's contacts. Create it in HubSpot under Development, Keys, Service keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request with the account's key and decodes its answer. status is 0 when HubSpot
// gave none.
func (a *Adapter) call(ctx context.Context, key, method, path string, input, output any) (status int, err error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	// A batch read that misses a contact deleted meanwhile answers 207 with the rest.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusMultiStatus {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return resp.StatusCode, errResponse
		}
	}
	return resp.StatusCode, nil
}

func statusIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusOK, http.StatusMultiStatus:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// read is call for a request that has to succeed: anything else is an issue of the account.
func (a *Adapter) read(ctx context.Context, key, method, path string, input, output any) (v1.CheckIssue, error) {
	status, err := a.call(ctx, key, method, path, input, output)
	return statusIssue(status), err
}
