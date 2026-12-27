// Package chargebee imports the customers of a Chargebee site and receives the events of its
// subscriptions and invoices.
package chargebee

import (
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
	"github.com/getsphericon/integrations/internal/billing"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed chargebee.png
var logo string

const (
	ID              = "chargebee"
	SettingsVersion = 1

	customersStream = "customers"
	siteSetting     = "site"
	keySetting      = "apiKey"
	usernameSetting = "username"
	passwordSetting = "password"

	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Chargebee response")
	// A site is one label of the host, so it can point nowhere but at Chargebee.
	siteName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

type Adapter struct {
	client http.Client
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The key must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Chargebee", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryPayments()},
		RequestHeaders: []string{"Authorization"},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["username","password"],"properties":{"username":{"type":"string","title":"Webhook username","description":"A user name of your own, entered in Chargebee as the webhook's basic authentication.","minLength":1,"maxLength":128,"pattern":"^[^:]+$"},"password":{"type":"string","title":"Webhook password","description":"A long random value of your own. Chargebee sends it with every event to prove where the event comes from.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the customers of a Chargebee site and react when trials are about to end, subscriptions start, change or are canceled, and invoices are paid or fail.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/chargebee",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a read-only key", Body: "In Chargebee, open Settings, Configure Chargebee, API Keys and add a read-only key that may read both transactional data and the product catalog. Enter it with the site name, the part of your address before .chargebee.com. A test site, whose name ends in -test, has keys of its own and is connected as an account of its own. The site needs Product Catalog 2.0."},
			{Title: "Choose what to import", Body: "Import the customers of the site. Chargebee records no marketing consent, so they receive no marketing email until you record one."},
			{Title: "Receive events", Body: "In Chargebee, open Settings, Configure Chargebee, Webhooks and add a webhook with API version v2 and the address shown for this source. Turn on basic authentication and enter the same user name and password here. Select the events subscription created, created with backdating, started, changed, changed with backdating, cancellation scheduled, scheduled cancellation removed, cancelled, canceled with backdating, reactivated, reactivated with backdating, trial end reminder, payment succeeded and payment failed."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["site","apiKey"],"properties":{"site":{"type":"string","title":"Site name","description":"The part of your Chargebee address before .chargebee.com, such as example or example-test.","pattern":"^[a-z0-9][a-z0-9-]{0,62}$"},"apiKey":{"type":"string","title":"Read-only API key","description":"A read-only key of the site. Create it in Chargebee under API Keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

type account struct{ site, key string }

func accountOf(credentials map[string]string) (account, bool) {
	out := account{credentials[siteSetting], credentials[keySetting]}
	return out, siteName.MatchString(out.site) && out.key != ""
}

// get reads path with the key and decodes a successful answer into output. status is 0 when
// Chargebee gave none.
func (a *Adapter) get(ctx context.Context, s account, path string, output any) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+s.site+".chargebee.com/api/v2"+path, nil)
	if err != nil {
		return 0, errResponse
	}
	req.SetBasicAuth(s.key, "")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return resp.StatusCode, errResponse
		}
	}
	return resp.StatusCode, nil
}

// CheckConnection names the account by its site, which stays the same when the key is replaced and
// keeps a test site, a site of its own, apart from the live one.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := accountOf(req.GetCredentials())
	if !ok {
		return billing.Unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	// The import reads customers and the events read the catalog.
	for _, path := range []string{"/customers?limit=1", "/items?limit=1"} {
		status, err := a.get(ctx, s, path, &struct{}{})
		if err != nil {
			return nil, err
		}
		// There is no site of that name.
		if status == http.StatusNotFound {
			return billing.Unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
		}
		// A site with Product Catalog 1.0 has no items to read.
		if status == http.StatusBadRequest && strings.HasPrefix(path, "/items") {
			return billing.Unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
		}
		if issue := billing.StatusIssue(status); issue != nil {
			return billing.Unavailable(issue), nil
		}
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: s.site}, nil
}
