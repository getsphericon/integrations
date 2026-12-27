// Package wix imports the contacts and paid orders of a Wix site and receives the order webhooks of
// an app the site's owner made for it.
package wix

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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

	apiURL = "https://www.wixapis.com"
	// An order with many lines takes more than a megabyte, so a page of orders is small.
	maxResponseSize = 16 << 20
	contactPageSize = 100
	orderPageSize   = 10
	// A longer cursor than a checkpoint holds cannot be taken up again.
	maxCheckpoint = 8192
)

var (
	guid        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	errResponse = errors.New("invalid Wix response")
)

type Adapter struct {
	client http.Client
}

// New takes the client that calls Wix's API. The optional client supplies the transport for controlled
// fixtures or operator policy.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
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
			{Title: "Receive paid orders (optional)", Body: "In your Wix account's custom apps, create an app for yourself. Give it the Read Orders permission and add the eCommerce webhooks Order Approved, Payment Status Updated, Order Canceled and Refund Completed with the webhook address shown here. Release a version and install the app on this site; no review is needed. Copy the public key from the app's Webhooks page into the settings here."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey","siteId"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A key of the Wix account that owns the site.","minLength":1,"maxLength":4096,"writeOnly":true},"siteId":{"type":"string","title":"Site ID","description":"The ID in the address of the site's dashboard, after /dashboard/. The whole address is accepted too.","minLength":1,"maxLength":512}}}`,
	}
}

type site struct{ id, key string }

func siteOf(credentials map[string]string) (site, bool) {
	id := strings.ToLower(strings.TrimSpace(credentials[siteSetting]))
	// A person may paste the address of the dashboard.
	if _, rest, found := strings.Cut(id, "/dashboard/"); found {
		id, _, _ = strings.Cut(rest, "/")
		id, _, _ = strings.Cut(id, "?")
	}
	s := site{id: id, key: strings.TrimSpace(credentials[keySetting])}
	return s, guid.MatchString(s.id) && s.key != ""
}

// call sends one request about the site and decodes a successful answer into output. The error is set
// only when the context ended.
func (a *Adapter) call(ctx context.Context, s site, method, path string, input, output any) (int, *v1.Issue, error) {
	unavailable := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, unavailable, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL+path, body)
	if err != nil {
		return 0, unavailable, errResponse
	}
	req.Header.Set("Authorization", s.key)
	req.Header.Set("wix-site-id", s.id)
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
	case status >= 200 && status < 300:
		content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
		if err != nil || len(content) > maxResponseSize || json.Unmarshal(content, output) != nil {
			return status, unavailable, ctx.Err()
		}
		return status, nil, nil
	case status == http.StatusUnauthorized:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case status == http.StatusForbidden:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
	case status == http.StatusTooManyRequests:
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}, nil
	case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusPreconditionRequired:
		// The same request gets the same answer: the site ID is wrong, or the site lacks what is read.
		return status, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	default:
		return status, unavailable, nil
	}
}
