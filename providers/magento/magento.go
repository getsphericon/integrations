// Package magento imports the customers and paid orders of a Magento Open Source or Adobe Commerce
// store. Magento Open Source has no webhooks, so the store is only read.
package magento

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/publichttp"
	"golang.org/x/net/idna"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed magento.png
var logo string

const (
	ID              = "magento"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"

	storeSetting          = "storeUrl"
	consumerKeySetting    = "consumerKey"
	consumerSecretSetting = "consumerSecret"
	tokenSetting          = "accessToken"
	tokenSecretSetting    = "accessTokenSecret"

	ordersPath      = "/rest/V1/orders"
	customersPath   = "/rest/V1/customers/search"
	creditMemosPath = "/rest/V1/creditmemos"

	// The maximum length of an account's id, which the address is.
	maxAddress = 255
)

var errResponse = errors.New("invalid Magento response")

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
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, ImportStreams: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Magento and Adobe Commerce", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a Magento or Adobe Commerce store to import customer and order data.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/magento",
		SetupSections: []*v1.SetupSection{
			{Title: "Check the store", Body: "The store needs HTTPS with a valid certificate on the standard port. Its base URL in the configuration must be the address you enter. Adobe Commerce as a Cloud Service is not supported: it has no integration tokens."},
			{Title: "Create an integration", Body: "In the admin, open System, Extensions, Integrations and add one. Under API, give it only Sales, Operations, Orders (with Actions, View) and Credit Memos, and Customers. Save, activate it and copy the four values: consumer key, consumer secret, access token and access token secret."},
			{Title: "If correct values are refused", Body: "Check that the server's clock is right and that no proxy removes the Authorization header. The address must use the scheme and host the store itself sees."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders, and to keep reading their changes. No webhooks are used."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["storeUrl","consumerKey","consumerSecret","accessToken","accessTokenSecret"],"properties":{"storeUrl":{"type":"string","title":"Store address","description":"The store's base URL, such as https://example.com or https://example.com/shop.","minLength":1,"maxLength":255},"consumerKey":{"type":"string","title":"Consumer key","description":"Shown by the integration under System, Extensions, Integrations.","minLength":1,"maxLength":255,"writeOnly":true},"consumerSecret":{"type":"string","title":"Consumer secret","description":"Shown by the integration next to its consumer key.","minLength":1,"maxLength":255,"writeOnly":true},"accessToken":{"type":"string","title":"Access token","description":"Shown by the integration once it is activated.","minLength":1,"maxLength":255,"writeOnly":true},"accessTokenSecret":{"type":"string","title":"Access token secret","description":"Shown by the integration next to its access token.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

// The parts of a store's address a person may paste that are below the base URL.
var addressSuffixes = []string{"admin", "rest"}

// normalizeAddress is the host and the path of a store's base URL, written one way however it was
// typed. A store is called over HTTPS on the standard port only.
func normalizeAddress(typed string) (string, bool) {
	typed = strings.TrimSpace(typed)
	if !strings.Contains(typed, "://") {
		typed = "https://" + typed
	}
	u, err := url.Parse(typed)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return "", false
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(u.Hostname(), "."))
	// A name without a dot is not a public one, and this also leaves out an IPv6 literal.
	if err != nil || !strings.Contains(host, ".") || strings.Contains(host, ":") {
		return "", false
	}
	address := strings.ToLower(host)
	for segment := range strings.SplitSeq(path.Clean("/"+u.Path), "/") {
		if segment == "" {
			continue
		}
		if strings.EqualFold(segment, addressSuffixes[0]) || strings.EqualFold(segment, addressSuffixes[1]) {
			break
		}
		address += "/" + url.PathEscape(segment)
	}
	return address, len(address) <= maxAddress
}

type store struct {
	address                                         string // The normalized host and path, which is the account's id.
	consumerKey, consumerSecret, token, tokenSecret string
}

func storeOf(credentials map[string]string) (store, bool) {
	address, ok := normalizeAddress(credentials[storeSetting])
	s := store{
		address: address, consumerKey: credentials[consumerKeySetting], consumerSecret: credentials[consumerSecretSetting],
		token: credentials[tokenSetting], tokenSecret: credentials[tokenSecretSetting],
	}
	return s, ok && s.consumerKey != "" && s.consumerSecret != "" && s.token != "" && s.tokenSecret != ""
}

// explain reads what the status alone does not tell.
func explain(answer exchange.Answer) *v1.Issue {
	success := answer.Status >= 200 && answer.Status < 300
	media, _, _ := mime.ParseMediaType(answer.Header.Get("Content-Type"))
	switch {
	// Whoever answers, a redirect is about the address and a 429 about the calls.
	case answer.Status == http.StatusTooManyRequests, answer.Status >= 300 && answer.Status < 400:
		return nil
	// The common rules tell a success that was cut off from one that is too large.
	case success && len(answer.Body) == 0:
		return nil
	// An answer that is not JSON is a firewall's or a maintenance page, which says nothing of the store.
	case media != "application/json" || !json.Valid(answer.Body):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	var failure struct{ Message string }
	// A body of another shape leaves the message empty.
	_ = json.Unmarshal(answer.Body, &failure)
	switch answer.Status {
	case http.StatusUnauthorized:
		// Magento answers 401 to a resource the integration was not given, too.
		if strings.Contains(failure.Message, "%resources") {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		}
	// Magento refuses a token of a wrong length as bad input.
	case http.StatusBadRequest:
		if strings.Contains(failure.Message, "token length") {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		}
		// What else it refuses, such as the time of a clock set wrong, stays refused until it is set right.
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case http.StatusNotFound:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

// search reads one page of a list and decodes it into output.
func (a *Adapter) search(ctx context.Context, s store, resource string, query criteria, output any) (*v1.Issue, error) {
	values := query.values()
	// The address is written as it is sent, so it is what is signed.
	address := "https://" + s.address + resource
	nonce, timestamp := newNonce(), strconv.FormatInt(time.Now().Unix(), 10)
	request := a.service.Request(ctx).SetQueryParamsFromValues(values).
		SetHeader("Authorization", s.authorization(http.MethodGet, address, values, nonce, timestamp))
	answer, err := a.service.Do(request, http.MethodGet, address, output)
	return answer.Issue, err
}
