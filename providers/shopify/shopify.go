// Package shopify implements Shopify Admin API authorization.
package shopify

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
	"resty.dev/v3"
)

//go:embed shopify.png
var shopifyLogo string

const (
	ID              = "shopify"
	SettingsVersion = 1
	graphqlPath     = "/admin/api/2026-10/graphql.json"
)

var (
	shopDomain     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.myshopify\.com$`)
	requiredScopes = [...]string{"read_customers", "read_orders"}
	errResponse    = errors.New("invalid Shopify response")
)

type Adapter struct {
	service *exchange.Service
}

// New takes the client that calls the stores' APIs. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, OAuth: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(shopifyLogo),
		ProviderId: ID, DisplayName: "Shopify", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCommerce()},
		RequestHeaders: []string{"X-Shopify-Hmac-Sha256", "X-Shopify-Shop-Domain", "X-Shopify-Topic"},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: orderSubscriptionTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				{Id: "customers", DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: "orders", DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: orderSubscriptionTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(5 * time.Minute)},
			},
		},
		Description:      "Connect a Shopify store to import customer and order data and receive business events.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/shopify",
		SetupSections: []*v1.SetupSection{
			{Title: "Authorize the store", Body: "Enter the store’s .myshopify.com domain, then approve access to customers and orders in Shopify. Repeat for each store."},
			{Title: "Choose what to import", Body: "Open a store to configure historical imports and live order events separately."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["shop"],"properties":{"shop":{"type":"string","title":"Shopify store domain","description":"The address that ends with .myshopify.com, such as example-store.myshopify.com. Find it in the Shopify admin under Settings, Domains."}}}`,
		Oauth:             &v1.OAuthSetup{RequiredScopes: append([]string(nil), requiredScopes[:]...)},
	}
}

// call posts a request to the store and decodes a successful answer into output.
func (a *Adapter) call(request *resty.Request, shop, path, token string, output any) (int, *v1.Issue, error) {
	if !shopDomain.MatchString(shop) {
		return 0, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	if token != "" {
		request.SetHeader("X-Shopify-Access-Token", token)
	}
	answer, err := a.service.Do(request, http.MethodPost, "https://"+shop+path, output)
	return answer.Status, answer.Issue, err
}

// explain reads the errors of a GraphQL answer, which come with a successful status, and the 423 of a
// locked shop.
// https://shopify.dev/docs/api/usage/response-codes
func explain(answer exchange.Answer) *v1.Issue {
	switch status := answer.Status; {
	case status == http.StatusLocked:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case status < 200 || status >= 300:
		return nil
	}
	var body struct {
		Errors []struct{ Extensions struct{ Code string } }
	}
	// Errors of another shape are errors too: without them an order would read as one that is not there.
	if answer.Status != http.StatusOK || json.Unmarshal(answer.Body, &body) != nil {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	var issue *v1.Issue
	for _, failure := range body.Errors {
		switch failure.Extensions.Code {
		case "ACCESS_DENIED":
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		case "THROTTLED":
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		default:
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
	}
	return issue
}
