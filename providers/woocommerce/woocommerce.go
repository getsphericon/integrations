// Package woocommerce imports the customers and orders of a WooCommerce store and receives its paid
// orders, with their later refunds and cancellations.
package woocommerce

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"github.com/getsphericon/integrations"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	indexPath       = "/wp-json/"
	apiPath         = "/wp-json/wc/v3"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid WooCommerce response")

type Adapter struct {
	client http.Client
}

// New guards the store's address, which a member types, against private networks by default. The
// optional client supplies the transport for controlled fixtures or operator policy.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = publichttp.NewClient()
	}
	copy := *client
	// The API key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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
			{Title: "Check the store", Body: "The store needs WooCommerce 5.8 or newer, HTTPS with a valid certificate on the standard port, and permalinks other than Plain (WordPress Settings, Permalinks)."},
			{Title: "Create an API key", Body: "In the WordPress admin, open WooCommerce, Settings, Advanced, REST API and add a key for a user who is an administrator or shop manager. Choose Read/Write: receiving orders creates a webhook, which needs write access. Copy the consumer key and consumer secret at once, they are shown once."},
			{Title: "If a correct key is refused", Body: "Some hosts remove the Authorization header before WordPress sees it. Ask the host to pass it on to PHP. The key is never sent in the address instead, where logs would keep it. A security plugin or firewall must also allow requests to /wp-json/."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders. No marketing consent is imported, as WooCommerce records none."},
			{Title: "Receive paid orders", Body: "Set a webhook secret and turn on Orders. The webhooks are created in the store for you. WooCommerce turns a webhook off after repeated failed deliveries; turning Orders off and on restores it."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["storeUrl","consumerKey","consumerSecret"],"properties":{"storeUrl":{"type":"string","title":"Store address","description":"The address of the shop's WordPress site, such as https://example.com or https://example.com/shop. Find it in the WordPress admin under Settings, General, Site Address.","minLength":1,"maxLength":255},"consumerKey":{"type":"string","title":"Consumer key","description":"Starts with ck_. Create it under WooCommerce, Settings, Advanced, REST API.","minLength":1,"maxLength":128,"writeOnly":true},"consumerSecret":{"type":"string","title":"Consumer secret","description":"Starts with cs_. It is shown together with the consumer key, once.","minLength":1,"maxLength":128,"writeOnly":true}}}`,
	}
}

// answer is what the store said. status is 0 when it gave no answer. api is false when the body is
// not JSON: a security plugin's page, a maintenance page or a server error, which says nothing of
// the store's data.
type answer struct {
	status int
	api    bool
	code   string // WordPress's error code.
	total  int    // How many rows a list has on all its pages, -1 when the store does not say.
}

func (a answer) issue() v1.CheckIssue {
	switch {
	case a.status == http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	// The address is not the one the store answers at, for example without its "www".
	case a.status >= 300 && a.status < 400:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case !a.api:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	case a.status == http.StatusOK || a.status == http.StatusCreated:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case a.status == http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case a.status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	// WordPress runs there without WooCommerce's API.
	case a.status == http.StatusNotFound && a.code == "rest_no_route":
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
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
// successful answer into output. The error is set only when the context ended or a successful answer
// cannot be read.
func (a *Adapter) call(ctx context.Context, s store, method, path string, query url.Values, input, output any) (answer, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return answer{}, errResponse
		}
		body = bytes.NewReader(payload)
	}
	target := "https://" + s.address + apiPath + path
	if path == indexPath {
		target = "https://" + s.address + indexPath
	}
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return answer{}, errResponse
	}
	// WordPress takes a key sent to the index for an Application Password and refuses it.
	if path != indexPath {
		req.SetBasicAuth(s.key, s.secret)
	}
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return answer{}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	result := answer{status: resp.StatusCode, total: -1}
	if total, err := strconv.Atoi(resp.Header.Get("X-WP-Total")); err == nil && total >= 0 {
		result.total = total
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil || len(content) > maxResponseSize {
		return answer{status: resp.StatusCode}, ctx.Err()
	}
	// Some plugins write a byte order mark before the JSON.
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	result.api = media == "application/json" && json.Valid(content)
	if !result.api {
		return result, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		var failure struct{ Code string }
		// An error that is not an object leaves the code empty.
		_ = json.Unmarshal(content, &failure)
		result.code = failure.Code
		return result, nil
	}
	if output != nil && json.Unmarshal(content, output) != nil {
		return result, errResponse
	}
	return result, nil
}
