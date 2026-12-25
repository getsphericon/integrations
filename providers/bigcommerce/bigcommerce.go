// Package bigcommerce imports the customers, newsletter subscribers and paid orders of a
// BigCommerce store and receives its order webhooks.
package bigcommerce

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
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed bigcommerce.png
var logo string

const (
	ID              = "bigcommerce"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"
	ordersTopic     = "orders"

	hashSetting   = "storeHash"
	tokenSetting  = "accessToken"
	webhookSecret = "webhookSecret"

	apiURL          = "https://api.bigcommerce.com/stores/"
	maxResponseSize = 4 << 20
)

var (
	storeHash   = regexp.MustCompile(`^[a-z0-9]{1,32}$`)
	errResponse = errors.New("invalid BigCommerce response")
)

type Adapter struct {
	client http.Client
}

// New takes the client that calls BigCommerce's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The access token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "BigCommerce", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCommerce()},
		RequestHeaders: []string{secretHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["webhookSecret"],"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"A long random value of your own, of letters, digits, hyphens and underscores. The store sends it with every order event.","minLength":16,"maxLength":128,"pattern":"^[A-Za-z0-9_-]+$","writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ordersTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: ordersTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a BigCommerce store to import customer and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/bigcommerce",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API account", Body: "In the BigCommerce control panel, open Settings, Store-level API accounts and create a V2/V3 API token with the Customers and Orders scopes set to read-only. No other scope is needed. Copy the access token at once, it is shown once."},
			{Title: "Find the store hash", Body: "It is the part of the API path after /stores/, shown with the new API account: in https://api.bigcommerce.com/stores/abc123/v3/ it is abc123."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders. Marketing consent is imported only for people who signed up to the newsletter on the storefront."},
			{Title: "Receive paid orders", Body: "Set a webhook secret and turn on Orders. The webhooks are created in the store for you. BigCommerce turns a webhook off after two days of failed deliveries or 90 days without events; turning Orders off and on restores it."},
			{Title: "Replace the API account", Body: "Only the API account that created the webhooks sees them. Turn Orders off before you replace it, or delete the old account."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["storeHash","accessToken"],"properties":{"storeHash":{"type":"string","title":"Store hash","description":"The part of the API path after /stores/, such as abc123. The whole API path is accepted too.","minLength":1,"maxLength":255},"accessToken":{"type":"string","title":"Access token","description":"The access token of a store-level API account.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

type store struct{ hash, token string }

func storeOf(credentials map[string]string) (store, bool) {
	hash := strings.TrimSpace(credentials[hashSetting])
	// The control panel shows the API path, which a person may paste whole.
	if _, rest, found := strings.Cut(hash, "/stores/"); found {
		hash, _, _ = strings.Cut(rest, "/")
	}
	s := store{hash: hash, token: strings.TrimSpace(credentials[tokenSetting])}
	return s, storeHash.MatchString(s.hash) && s.token != ""
}

// call sends one request to the store's API and decodes a successful answer into output, which stays
// as it was when the store answers that there is nothing. The error is set only when the context ended.
// A caller that reads one record takes a 404 by its status: the issue is that of a list.
func (a *Adapter) call(ctx context.Context, s store, method, path string, query url.Values, input, output any) (int, v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, unavailable, errResponse
		}
		body = bytes.NewReader(payload)
	}
	target := apiURL + s.hash + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, unavailable, errResponse
	}
	req.Header.Set("X-Auth-Token", s.token)
	// The V2 API answers XML unless asked for JSON.
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; {
	case status == http.StatusNoContent:
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status >= 200 && status < 300:
		content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
		if err != nil || len(content) > maxResponseSize || (output != nil && json.Unmarshal(content, output) != nil) {
			return status, unavailable, ctx.Err()
		}
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status == http.StatusUnauthorized || status == http.StatusNotFound:
		// The API has no path for a store hash it does not know.
		return status, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return status, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusTooManyRequests:
		return status, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	default:
		return status, unavailable, nil
	}
}
