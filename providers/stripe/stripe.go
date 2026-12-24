// Package stripe imports the customers of a Stripe account and receives the events of its
// subscriptions and invoices.
package stripe

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed stripe.png
var logo string

const (
	ID              = "stripe"
	SettingsVersion = 1

	customersStream = "customers"
	keySetting      = "apiKey"
	secretSetting   = "signingSecret"

	liveKeyPrefix = "rk_live_"
	testKeyPrefix = "rk_test_"

	baseURL = "https://api.stripe.com"
	// apiVersion fixes the shapes of what is read back, whatever the account's default version is.
	apiVersion      = "2026-12-16.endive"
	maxResponseSize = 16 << 20
)

var errResponse = errors.New("invalid Stripe response")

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
		ProviderId: ID, DisplayName: "Stripe", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryPayments()},
		RequestHeaders: []string{signatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["signingSecret"],"properties":{"signingSecret":{"type":"string","title":"Signing secret","description":"The secret Stripe shows for your webhook endpoint, starting with whsec_. Find it in the Stripe Dashboard under Webhooks, on the endpoint's page.","pattern":"^whsec_","maxLength":256,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			}},
		},
		Description:      "Import the customers of a Stripe account and react when trials end, subscriptions start, change or are canceled, and invoices are paid or fail.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/stripe",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a restricted key", Body: "In the Stripe Dashboard, open API keys, choose Create secret key, then custom permissions. Set Read for Customers, Products and Accounts (listed under Connect), and leave everything else at None. The key starts with rk_live_, or with rk_test_ for a sandbox, which is connected as an account of its own."},
			{Title: "Choose what to import", Body: "Import the customers of the account. Stripe records no marketing consent, so they receive no marketing email until you record one. Customers created after an import arrive with the next one."},
			{Title: "Receive events", Body: "In the Stripe Dashboard, open Webhooks and add a destination for events of your account, with the Snapshot payload style and the latest API version. Select customer.subscription.created, customer.subscription.updated, customer.subscription.deleted, customer.subscription.trial_will_end, invoice.paid and invoice.payment_failed. Choose Webhook endpoint, enter the address shown for this source, and copy the endpoint's signing secret here."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"Restricted API key","description":"A restricted key that may read Customers, Products and Accounts. Create it in the Stripe Dashboard under API keys.","pattern":"^rk_(live|test)_","maxLength":512,"writeOnly":true}}}`,
	}
}

// restricted reports whether the key is a restricted one: a secret key could move money, so it is
// never taken.
func restricted(key string) bool {
	return strings.HasPrefix(key, liveKeyPrefix) || strings.HasPrefix(key, testKeyPrefix)
}

// get reads path with the key and decodes a successful answer into output. status is 0 when Stripe
// gave none.
func (a *Adapter) get(ctx context.Context, key, path string, output any) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Stripe-Version", apiVersion)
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

func statusIssue(status int) v1.CheckIssue {
	switch status {
	case http.StatusOK:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// CheckConnection names the account by its id, which stays the same when the key is replaced. Test
// data is named apart, since a test key answers with the id of the live account it belongs to.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	key := req.GetCredentials()[keySetting]
	if !restricted(key) {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	var account struct{ ID string }
	// The import and the events need each of these reads, so a key that lacks one is not connected.
	for _, read := range []struct {
		path   string
		output any
	}{{"/v1/account", &account}, {"/v1/customers?limit=1", &struct{}{}}, {"/v1/products?limit=1", &struct{}{}}} {
		status, err := a.get(ctx, key, read.path, read.output)
		if err != nil {
			return nil, err
		}
		if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return unavailable(issue), nil
		}
	}
	if !strings.HasPrefix(account.ID, "acct_") {
		return nil, errResponse
	}
	if strings.HasPrefix(key, testKeyPrefix) {
		account.ID += ":test"
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account.ID}, nil
}

func unavailable(issue v1.CheckIssue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
