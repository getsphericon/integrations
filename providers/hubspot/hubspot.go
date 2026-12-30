// Package hubspot imports the contacts of a HubSpot account and reads what happened to its deals.
package hubspot

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed hubspot.png
var logo string

const (
	ID              = "hubspot"
	SettingsVersion = 1

	contactsStream   = "contacts"
	dealsStream      = "deals"
	keySetting       = "serviceKey"
	subscriptionType = "subscriptionType"

	baseURL = "https://api.hubapi.com"
)

var errResponse = errors.New("invalid HubSpot response")

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, ImportStreams: adapter}
}

// explain reads the statuses HubSpot asks to wait after: of a record it is changing, and of an account it is
// moving to another data center, for up to a day.
// https://developers.hubspot.com/docs/api-reference/error-handling
func explain(answer exchange.Answer) *v1.Issue {
	const migrating = 477
	if answer.Status == http.StatusLocked || answer.Status == migrating {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	return nil
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "HubSpot", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			WonDeals: true,
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
				ParametersSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"subscriptionType":{"type":"string","title":"Marketing subscription type","description":"The exact name of the HubSpot subscription type that means marketing email. Find it in HubSpot under Settings, Marketing, Email, Subscription types. Leave it empty to import only who opted out of all email.","maxLength":200}}}`,
			}, {
				Id: dealsStream, DisplayName: "Deals", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the contacts of a HubSpot account with their lifecycle stage, custom properties and email subscription, and read when its deals are created, change stage, or are won or lost.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/hubspot",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a service key", Body: "In HubSpot, open Development, Keys, Service keys and create a key with the scopes crm.objects.contacts.read and crm.schemas.contacts.read. Add crm.objects.deals.read to read deals, and communication_preferences.read to import who subscribed to marketing email."},
			{Title: "Choose what to import", Body: "Open the account's contacts and choose the fields to import. Name the subscription type that means marketing email. A contact without a recorded consent is imported and receives no marketing email."},
			{Title: "Read deals", Body: "Turn on Deals. Changes are read from each deal's stage history, about once an hour. An event is about a contact of the deal, who needs an email address."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["serviceKey"],"properties":{"serviceKey":{"type":"string","title":"Service key","description":"The key that reads this account's contacts and deals. Create it in HubSpot under Development, Keys, Service keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request with the account's key and decodes a successful answer into output. A batch
// read that misses a contact deleted meanwhile succeeds with 207 and the rest.
func (a *Adapter) call(ctx context.Context, key, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(key)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, baseURL+path, output)
}
