// Package shopify implements Shopify Admin API authorization.
package shopify

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed shopify.png
var shopifyLogo string

const (
	ID              = "shopify"
	SettingsVersion = 1
	graphqlPath     = "/admin/api/2026-10/graphql.json"
	// A page of orders with their lines and refunds is the largest answer.
	maxResponseSize = 1 << 20
)

var (
	shopDomain     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.myshopify\.com$`)
	requiredScopes = [...]string{"read_customers", "read_orders"}
	errResponse    = errors.New("invalid Shopify response")
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// Shopify-bound secrets must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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

func (a *Adapter) request(ctx context.Context, shop, path, contentType, token string, body io.Reader, output any) (*v1.Issue, error) {
	if !shopDomain.MatchString(shop) {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+shop+path, body)
	if err != nil {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("X-Shopify-Access-Token", token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, ctx.Err()
		}
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		return nil, nil
	case http.StatusBadRequest, http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	case http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
}
