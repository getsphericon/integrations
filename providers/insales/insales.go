// Package insales imports the customers and paid orders of an InSales store and receives its order
// webhooks.
package insales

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

//go:embed insales.png
var logo string

const (
	ID              = "insales"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"
	ordersTopic     = "orders"

	shopSetting     = "shop"
	idSetting       = "apiId"
	passwordSetting = "apiPassword"
	tokenSetting    = "webhookToken"
)

var (
	// Only a shop's own host below the service's domain, so that the key goes nowhere else.
	shopHost    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.myinsales\.ru$`)
	errResponse = errors.New("invalid InSales response")
)

type Adapter struct {
	service *exchange.Service
}

// New takes the client that calls the store's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "InSales", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on Orders adds a token of its own to the webhook's address and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ordersTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: ordersTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect an InSales store to import customer and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/insales",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an access key", Body: "In the InSales admin, open Extensions (or Applications), For developers, and create a new access key. It gives an identifier and a password. Do not use your own admin login and password."},
			{Title: "Find the shop's host", Body: "Use the technical domain of the shop, which ends in .myinsales.ru, not your own domain. The example address next to the access key shows it."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders. No marketing consent is imported: InSales does not tell a subscriber apart from a customer who was never asked."},
			{Title: "Receive paid orders", Body: "Turn on Orders. The webhooks are created in the store for you. InSales does not promise to deliver every webhook, so the changes are also read again on a schedule."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["shop","apiId","apiPassword"],"properties":{"shop":{"type":"string","title":"Shop host","description":"The technical domain of the shop, such as example.myinsales.ru, without https://.","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.myinsales\\.ru$","maxLength":255},"apiId":{"type":"string","title":"Identifier","description":"The identifier of an access key, made in the admin under Extensions, For developers.","minLength":1,"maxLength":255},"apiPassword":{"type":"string","title":"Password","description":"The password shown with that identifier.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

type shop struct{ host, id, password string }

func shopOf(credentials map[string]string) (shop, *v1.Issue) {
	s := shop{
		host: strings.ToLower(strings.TrimSpace(credentials[shopSetting])),
		id:   strings.TrimSpace(credentials[idSetting]), password: strings.TrimSpace(credentials[passwordSetting]),
	}
	switch {
	case !shopHost.MatchString(s.host):
		return s, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case s.id == "" || s.password == "":
		return s, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return s, nil
}

// explain reads what the status alone does not tell.
func explain(answer exchange.Answer) *v1.Issue {
	// No shop answers at the host.
	if answer.Status == http.StatusNotFound {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

// call sends one request to the shop's API and decodes a successful answer into output. A caller that
// reads one record takes a 404 by its status.
func (a *Adapter) call(ctx context.Context, s shop, method, path string, query url.Values, input, output any) (int, *v1.Issue, error) {
	// InSales asks for the content type on every request.
	request := a.service.Request(ctx).SetBasicAuth(s.id, s.password).SetHeader("Content-Type", "application/json").
		SetQueryParamsFromValues(query)
	if input != nil {
		request.SetBody(input)
	}
	answer, err := a.service.Do(request, method, "https://"+s.host+path, output)
	return answer.Status, answer.Issue, err
}
