// Package woocommerce imports the customers and orders of a WooCommerce store and receives its paid
// orders, with their later refunds and cancellations.
package woocommerce

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/publichttp"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed woocommerce.png
var logo string

const (
	ID              = "woocommerce"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"
	ordersTopic     = "orders"

	storeSetting  = "storeUrl"
	keySetting    = "consumerKey"
	secretSetting = "consumerSecret"
	webhookSecret = "webhookSecret"

	// WordPress describes the site at its REST API's index.
	indexPath = "/wp-json/"
	apiPath   = "/wp-json/wc/v3"
)

var errResponse = errors.New("invalid WooCommerce response")

type Adapter struct {
	service *exchange.Service
}

// New guards the store's address, which a member types, against private networks by default. The
// optional client supplies the transport for controlled fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	if client == nil {
		client = publichttp.NewClient()
	}
	adapter := &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain))}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "WooCommerce", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCommerce()},
		RequestHeaders: []string{signatureHeader, topicHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookSecret"],"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"A long random value of your own, of letters, digits, hyphens and underscores. The store signs every order event with it.","minLength":16,"maxLength":128,"pattern":"^[A-Za-z0-9_-]+$","writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ordersTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				// WooCommerce cannot list the customers changed in a period.
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"}},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: ordersTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a WooCommerce store to import customer and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/woocommerce",
		SetupSections: []*v1.SetupSection{
			{Title: "Check the store", Body: "The store needs WooCommerce 7.6 or newer, HTTPS with a valid certificate on the standard port, and permalinks other than Plain (WordPress Settings, Permalinks)."},
			{Title: "Create an API key", Body: "In the WordPress admin, open WooCommerce, Settings, Advanced, REST API and add a key for a user who is an administrator or shop manager. Choose Read/Write: receiving orders creates a webhook, which needs write access. Copy the consumer key and consumer secret at once, they are shown once."},
			{Title: "If a correct key is refused", Body: "Some hosts remove the Authorization header before WordPress sees it. Ask the host to pass it on to PHP. The key is never sent in the address instead, where logs would keep it. A security plugin or firewall must also allow requests to /wp-json/."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders. No marketing consent is imported, as WooCommerce records none."},
			{Title: "Receive paid orders", Body: "Set a webhook secret and turn on Orders. The webhooks are created in the store for you. WooCommerce turns a webhook off after repeated failed deliveries; turning Orders off and on restores it."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["storeUrl","consumerKey","consumerSecret"],"properties":{"storeUrl":{"type":"string","title":"Store address","description":"The address of the shop's WordPress site, such as https://example.com or https://example.com/shop. Find it in the WordPress admin under Settings, General, Site Address.","minLength":1,"maxLength":255},"consumerKey":{"type":"string","title":"Consumer key","description":"Starts with ck_. Create it under WooCommerce, Settings, Advanced, REST API.","minLength":1,"maxLength":128,"writeOnly":true},"consumerSecret":{"type":"string","title":"Consumer secret","description":"Starts with cs_. It is shown together with the consumer key, once.","minLength":1,"maxLength":128,"writeOnly":true}}}`,
	}
}

// answered tells whether the store's API gave the answer. A body that is not JSON is a security plugin's
// page, a maintenance page or a server error, which says nothing of the store's data.
func answered(answer exchange.Answer) bool {
	media, _, _ := mime.ParseMediaType(answer.Header.Get("Content-Type"))
	return media == "application/json" && json.Valid(answer.Body)
}

// explain reads what the status alone does not tell.
func explain(answer exchange.Answer) *v1.Issue {
	switch {
	// Whoever answers, a redirect is about the address and a 429 about the calls.
	case answer.Status == http.StatusTooManyRequests, answer.Status >= 300 && answer.Status < 400:
		return nil
	case !answered(answer):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	case answer.Status == http.StatusNotFound:
		var failure struct{ Code string }
		// An error that is not an object leaves the code empty.
		_ = json.Unmarshal(answer.Body, &failure)
		// WordPress runs there without WooCommerce's API.
		if failure.Code == "rest_no_route" {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		}
	}
	return nil
}

// total is how many rows a list has on all its pages, -1 when the store does not say.
func total(answer exchange.Answer) int {
	if rows, err := strconv.Atoi(answer.Header.Get("X-WP-Total")); err == nil && rows >= 0 {
		return rows
	}
	return -1
}

type store struct {
	address     string // The normalized host and path, which is the account's id.
	key, secret string
}

func storeOf(credentials map[string]string) (store, bool) {
	address, ok := normalizeAddress(credentials[storeSetting])
	s := store{address: address, key: credentials[keySetting], secret: credentials[secretSetting]}
	return s, ok && s.key != "" && s.secret != ""
}

// call sends one request to the API with the store's key, or to the index without it, and decodes a
// successful answer into output.
func (a *Adapter) call(ctx context.Context, s store, method, path string, query url.Values, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetQueryParamsFromValues(query)
	if input != nil {
		request.SetBody(input)
	}
	// WordPress takes a key sent to the index for an Application Password and refuses it.
	if path == indexPath {
		return a.service.Do(request, method, "https://"+s.address+indexPath, output)
	}
	return a.service.Do(request.SetBasicAuth(s.key, s.secret), method, "https://"+s.address+apiPath+path, output)
}
