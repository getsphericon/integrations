// Package recurly imports the accounts of a Recurly site and receives the events of its
// subscriptions, invoices and payments.
package recurly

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
	"github.com/getsphericon/integrations/internal/billing"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed recurly.png
var logo string

const (
	ID              = "recurly"
	SettingsVersion = 1

	customersStream = "customers"
	keySetting      = "apiKey"
	regionSetting   = "region"
	secretSetting   = "signingSecret"

	// apiVersion fixes the shapes of what is read.
	apiVersion      = "application/vnd.recurly.v2021-02-25"
	maxResponseSize = 16 << 20
)

// hosts are the API's hosts by the region a site is kept in.
var hosts = map[string]string{"us": "v3.recurly.com", "eu": "v3.eu.recurly.com"}

var (
	errResponse = errors.New("invalid Recurly response")
	identifier  = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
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
		ProviderId: ID, DisplayName: "Recurly", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryPayments()},
		RequestHeaders: []string{signatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["signingSecret"],"properties":{"signingSecret":{"type":"string","title":"Webhook secret key","description":"The secret key Recurly shows for your webhook endpoint.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "Accounts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the accounts of a Recurly site and react when trials are about to end, subscriptions start, change or are canceled, and invoices are paid or payments fail.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/recurly",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a private API key", Body: "In Recurly, open Integrations, API Credentials and create a private API key, read-only if your site offers it. The key must be of one site. Choose the region your site is kept in. A sandbox site has keys of its own and is connected as an account of its own."},
			{Title: "Choose what to import", Body: "Import the accounts of the site. Recurly records no marketing consent, so they receive no marketing email until you record one."},
			{Title: "Receive events", Body: "In Recurly, open Integrations, Webhooks and add an endpoint with the JSON format and the address shown for this source, since XML webhooks are not signed. Select the subscription events created, updated, canceled, expired, reactivated and trial expiring, the charge invoice event paid (the invoice event closed too, if your site has invoices from before credit invoices) and the payment event failed, then copy the endpoint's secret key here."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey","region"],"properties":{"apiKey":{"type":"string","title":"Private API key","description":"A private API key of the site. Create it in Recurly under API Credentials.","minLength":1,"maxLength":512,"writeOnly":true},"region":{"type":"string","title":"Region","description":"Where the site is kept: us or eu.","enum":["us","eu"]}}}`,
	}
}

type account struct{ host, key string }

func accountOf(credentials map[string]string) (account, bool) {
	out := account{hosts[credentials[regionSetting]], credentials[keySetting]}
	return out, out.host != "" && out.key != ""
}

// get reads path with the key and decodes a successful answer into output. status is 0 when Recurly
// gave none.
func (a *Adapter) get(ctx context.Context, s account, path string, output any) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+s.host+path, nil)
	if err != nil {
		return 0, errResponse
	}
	req.SetBasicAuth(s.key, "")
	req.Header.Set("Accept", apiVersion)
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

// CheckConnection names the account by the id of the key's site, which stays the same when the key is
// replaced. A sandbox is a site of its own.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, ok := accountOf(req.GetCredentials())
	if !ok {
		return billing.Unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	var sites struct{ Data []struct{ ID string } }
	for _, read := range []struct {
		path   string
		output any
	}{{"/sites?limit=2", &sites}, {"/accounts?limit=1", &struct{}{}}} {
		status, err := a.get(ctx, s, read.path, read.output)
		if err != nil {
			return nil, err
		}
		if issue := billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return billing.Unavailable(issue), nil
		}
	}
	// A private key is one site's. With more, or none, there is no telling which the account is.
	if len(sites.Data) != 1 {
		return billing.Unavailable(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED), nil
	}
	if !identifier.MatchString(sites.Data[0].ID) {
		return nil, errResponse
	}
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: sites.Data[0].ID}, nil
}
