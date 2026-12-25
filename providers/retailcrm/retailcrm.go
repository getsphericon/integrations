// Package retailcrm imports the customers and paid orders of a RetailCRM (Simla.com) account and reads
// their changes from the account's history.
package retailcrm

import (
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

//go:embed retailcrm.png
var logo string

const (
	ID              = "retailcrm"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"

	hostSetting = "account"
	keySetting  = "apiKey"

	maxResponseSize = 16 << 20

	// The hosts of the service's systems, as its own list of domains names them:
	// https://infra-data.retailcrm.tech/crm-domains.json
	hostPattern = `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.(retailcrm\.(ru|pro|es|io)|simla\.(com|io)|rcrm-io\.ru)$`
)

var (
	// Only an account's own host below the service's domains, so that the key goes nowhere else.
	accountHost = regexp.MustCompile(hostPattern)
	errResponse = errors.New("invalid RetailCRM response")
)

type Adapter struct {
	client http.Client
}

// New takes the client that calls the account's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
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
		ProviderId: ID, DisplayName: "RetailCRM (Simla.com)", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce(), integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a RetailCRM (Simla.com) account to import customers and paid orders and read their changes.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/retailcrm",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In RetailCRM, open the integration settings, API access keys, and add a key. Allow reading of orders, customers and reference books (order_read, customer_read, reference_read). No write access is needed. Choose the stores the key reaches. Copy the key at once, it is not shown in full again."},
			{Title: "Find the account address", Body: "It is the host you open the system at, such as example.retailcrm.ru, example.retailcrm.pro or example.simla.com. Own domains are not accepted."},
			{Title: "Choose what to import", Body: "Open the account to import customers and paid orders. No consent is imported. An unsubscribe from email is imported where the system dates it on the customer; one recorded only in a subscription category is missed."},
			{Title: "How changes arrive", Body: "There are no webhooks to set up. New and changed records are read from the account's history on a schedule."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["account","apiKey"],"properties":{"account":{"type":"string","title":"Account address","description":"The host of your system, such as example.retailcrm.ru, without https://.","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.(retailcrm\\.(ru|pro|es|io)|simla\\.(com|io)|rcrm-io\\.ru)$","maxLength":255},"apiKey":{"type":"string","title":"API key","description":"A key with read access to orders, customers and reference books, made under API access keys.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

type account struct{ host, key string }

func accountOf(credentials map[string]string) (account, v1.CheckIssue) {
	acc := account{host: strings.ToLower(strings.TrimSpace(credentials[hostSetting])), key: strings.TrimSpace(credentials[keySetting])}
	switch {
	case !accountHost.MatchString(acc.host):
		return acc, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case acc.key == "":
		return acc, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return acc, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
}

// call reads one method of API v5 with the key.
func (a *Adapter) call(ctx context.Context, acc account, path string, query url.Values, output any) (v1.CheckIssue, error) {
	return a.get(ctx, acc, "/api/v5"+path, query, output)
}

// identity is the host of the account's technical domain, which the service states without a key and
// which stays the same whichever of the account's addresses was typed.
func (a *Adapter) identity(ctx context.Context, acc account) (string, v1.CheckIssue, error) {
	var info struct{ TechnicalURL string }
	issue, err := a.get(ctx, account{host: acc.host}, "/api/system-info", nil, &info)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return "", issue, err
	}
	address, err := url.Parse(info.TechnicalURL)
	if err != nil || !accountHost.MatchString(strings.ToLower(address.Host)) {
		return "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return strings.ToLower(address.Host), v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// get reads one address of the account and decodes a successful answer into output. The error is set
// only when the context ended. A refusal's message is read only to tell what was refused.
func (a *Adapter) get(ctx context.Context, acc account, path string, query url.Values, output any) (v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	target := "https://" + acc.host + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return unavailable, errResponse
	}
	if acc.key != "" {
		req.Header.Set("X-API-KEY", acc.key)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil || len(content) > maxResponseSize {
		return unavailable, ctx.Err()
	}
	var envelope struct {
		Success  bool
		ErrorMsg string
	}
	// A body of another shape is judged by its status.
	_ = json.Unmarshal(content, &envelope)
	switch status := resp.StatusCode; {
	// The service answers 503 to more than 10 requests a second.
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	case status == http.StatusOK:
		if !envelope.Success || json.Unmarshal(content, output) != nil {
			return unavailable, nil
		}
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status == http.StatusUnauthorized || strings.Contains(envelope.ErrorMsg, "apiKey"):
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case strings.HasPrefix(envelope.ErrorMsg, "Account does not exist") || status == http.StatusNotFound || (status >= 300 && status < 400):
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	case status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	default:
		return unavailable, nil
	}
}
