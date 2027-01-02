// Package wix imports the contacts and paid orders of a Wix site and receives the order webhooks of
// an app the site's owner made for it.
package wix

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed wix.png
var logo string

const (
	ID              = "wix"
	SettingsVersion = 1

	contactsStream = "contacts"
	ordersStream   = "orders"

	keySetting       = "apiKey"
	siteSetting      = "siteId"
	publicKeySetting = "publicKey"

	apiURL          = "https://www.wixapis.com"
	contactPageSize = 100
	// An order with many lines takes more than a megabyte, so a page of orders is small.
	orderPageSize = 10
	// A longer cursor than a checkpoint holds cannot be taken up again.
	maxCheckpoint = 8192
)

var (
	guid        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	errResponse = errors.New("invalid Wix response")
)

type Adapter struct {
	service *exchange.Service
}

// New takes the client that calls Wix's API. The optional client supplies the transport for controlled
// fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Wix", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce(), integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["publicKey"],"properties":{"publicKey":{"type":"string","title":"Public key","description":"The public key of your Wix app, shown on the Webhooks page of its dashboard.","minLength":100,"maxLength":4096}}}`,
			},
			ImportStreams: []*v1.ImportStream{
				{Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a Wix site to import contacts and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/wix",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In the Wix API Keys Manager, as the account owner or a co-owner, create a key for this site only with the Read Contacts and Read Orders permissions. Copy it at once."},
			{Title: "Find the site ID", Body: "Open the site's dashboard. The ID is the part of the address after /dashboard/."},
			{Title: "Choose what to import", Body: "Open the site to import contacts and past orders, and to keep reading their changes. Email consent is taken from the subscription status Wix keeps."},
			{Title: "Receive paid orders (optional)", Body: "In your Wix account's custom apps, create an app for yourself. Give it the Read Orders permission and add the eCommerce webhooks Order Approved, Payment Status Updated, Order Canceled and Order Transactions Refund Completed with the webhook address shown here. Release a version and install the app on this site; no review is needed. Copy the public key from the app's Webhooks page into the settings here."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey","siteId"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A key of the Wix account that owns the site.","minLength":1,"maxLength":4096,"writeOnly":true},"siteId":{"type":"string","title":"Site ID","description":"The ID in the address of the site's dashboard, after /dashboard/. The whole address is accepted too.","minLength":1,"maxLength":512}}}`,
	}
}

type site struct{ id, key string }

func siteOf(credentials map[string]string) (site, bool) {
	id := strings.ToLower(strings.TrimSpace(credentials[siteSetting]))
	// A person may paste the address of the dashboard.
	if address, err := url.Parse(id); err == nil {
		if _, rest, found := strings.Cut(address.Path, "/dashboard/"); found {
			id, _, _ = strings.Cut(rest, "/")
		}
	}
	s := site{id: id, key: strings.TrimSpace(credentials[keySetting])}
	return s, guid.MatchString(s.id) && s.key != ""
}

// explain reads what the status alone does not tell.
func explain(answer exchange.Answer) *v1.Issue {
	switch answer.Status {
	// The same request gets the same answer: the site ID is wrong, or the site lacks what is read.
	case http.StatusBadRequest, http.StatusNotFound, http.StatusPreconditionRequired:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

// call sends one request about the site and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, s site, method, path string, input, output any) (int, *v1.Issue, error) {
	// Wix takes the key with no scheme before it.
	request := a.service.Request(ctx).SetHeader("Authorization", s.key).SetHeader("wix-site-id", s.id)
	if input != nil {
		request.SetBody(input)
	}
	answer, err := a.service.Do(request, method, apiURL+path, output)
	return answer.Status, answer.Issue, err
}
