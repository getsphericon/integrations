// Package magento imports the customers and paid orders of a Magento Open Source or Adobe Commerce
// store. Magento Open Source has no webhooks, so the store is only read.
package magento

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	maxAddress      = 255
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid Magento response")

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
	// The signed request must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["storeUrl","consumerKey","consumerSecret","accessToken","accessTokenSecret"],"properties":{"storeUrl":{"type":"string","title":"Store address","description":"The store's base URL, such as https://example.com or https://example.com/shop.","minLength":1,"maxLength":255},"consumerKey":{"type":"string","title":"Consumer key","description":"Shown by the integration under System, Extensions, Integrations.","minLength":1,"maxLength":255,"writeOnly":true},"consumerSecret":{"type":"string","title":"Consumer secret","minLength":1,"maxLength":255,"writeOnly":true},"accessToken":{"type":"string","title":"Access token","minLength":1,"maxLength":255,"writeOnly":true},"accessTokenSecret":{"type":"string","title":"Access token secret","minLength":1,"maxLength":255,"writeOnly":true}}}`,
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

// search reads one page of a list and decodes it into output. The error is set only when the context
// ended or the request could not be made.
func (a *Adapter) search(ctx context.Context, s store, resource string, query criteria, output any) (*v1.Issue, error) {
	unavailable := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	values := query.values()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+s.address+resource+"?"+values.Encode(), nil)
	if err != nil {
		return unavailable, errResponse
	}
	nonce, timestamp := newNonce(), strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Authorization", s.authorization(req.Method, "https://"+req.URL.Host+req.URL.EscapedPath(), values, nonce, timestamp))
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	// The address is not the one the store answers at.
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	// An answer that is not JSON is a firewall's or a maintenance page, which says nothing of the store.
	if err != nil || len(content) > maxResponseSize || media != "application/json" || !json.Valid(content) {
		return unavailable, ctx.Err()
	}
	var failure struct{ Message string }
	// A body of another shape leaves the message empty.
	_ = json.Unmarshal(content, &failure)
	switch resp.StatusCode {
	case http.StatusOK:
		if json.Unmarshal(content, output) != nil {
			return unavailable, nil
		}
		return nil, nil
	case http.StatusUnauthorized:
		// Magento answers 401 to a resource the integration was not given, too.
		if strings.Contains(failure.Message, "%resources") {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
		}
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	// Magento refuses a token of a wrong length as bad input.
	case http.StatusBadRequest:
		if strings.Contains(failure.Message, "token length") {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
		}
		// What else it refuses, such as the time of a clock set wrong, stays refused until it is set right.
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	case http.StatusNotFound:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	default:
		return unavailable, nil
	}
}
