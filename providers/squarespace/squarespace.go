// Package squarespace imports the contacts and paid orders of a Squarespace site.
package squarespace

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed squarespace.png
var logo string

const (
	ID              = "squarespace"
	SettingsVersion = 1

	contactsStream = "contacts"
	ordersStream   = "orders"

	keySetting = "apiKey"

	apiURL = "https://api.squarespace.com"
)

var errResponse = errors.New("invalid Squarespace response")

type Adapter struct {
	service *exchange.Service
}

// New takes the client that calls Squarespace's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, ImportStreams: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Squarespace", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{
				{Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"}},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a Squarespace site to import contacts, their marketing consent and order data.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/squarespace",
		SetupSections: []*v1.SetupSection{
			{Title: "Check the site's plan", Body: "Squarespace gives API keys on some site plans only. Its developer documentation says an API key for a custom application needs the Commerce Advanced plan, while its Help Center also lists the Orders and Transactions APIs for the Core, Plus and Advanced plans."},
			{Title: "Generate an API key", Body: "In the site, find Developer API Keys and generate a key with the Orders, Transactions and Contacts permissions, each Read Only. Copy it at once, it is shown once."},
			{Title: "Choose what to import", Body: "Import the contacts with their marketing consent, and past orders. Squarespace also marks as accepting marketing the people the site owner added or imported that way, and does not tell them apart, so they are imported as subscribed. New orders are read again periodically: Squarespace sends no live events to an API key."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A key of the site with read-only access to Orders, Transactions and Contacts.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

// call reads from the site's API and decodes a successful answer into output.
func (a *Adapter) call(ctx context.Context, key, path string, query url.Values, output any) (*v1.Issue, error) {
	request := a.service.Request(ctx).SetAuthToken(key).SetQueryParamsFromValues(query)
	answer, err := a.service.Do(request, http.MethodGet, apiURL+path, output)
	return answer.Issue, err
}

func keyOf(credentials map[string]string) string { return strings.TrimSpace(credentials[keySetting]) }

// website is the id of the one site the key belongs to.
func (a *Adapter) website(ctx context.Context, key string) (string, *v1.Issue, error) {
	var reply struct {
		ID string `exchange:"required"`
	}
	issue, err := a.call(ctx, key, "/1.0/authorization/website", nil, &reply)
	return reply.ID, issue, err
}

// CheckConnection names the site by its id, which stays the same when the key is replaced, and reads
// what each stream reads.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	unavailable := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		access := v1.CheckState_CHECK_STATE_UNKNOWN
		if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}
	}
	key := keyOf(req.GetAccount().GetCredentials().GetValues())
	if key == "" {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	site, issue, err := a.website(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	issues := map[string]*v1.Issue{}
	for _, read := range [...]struct {
		stream, path string
		query        url.Values
		output       any
	}{
		{contactsStream, "/v1/contacts", url.Values{"pageSize": {"1"}}, &paged{}},
		{ordersStream, "/1.0/commerce/orders", nil, &paged{}},
		{ordersStream, "/1.0/commerce/transactions", nil, &transactions{}},
	} {
		issue, err := a.call(ctx, key, read.path, read.query, read.output)
		if err != nil {
			return nil, err
		}
		switch issue.GetKind() {
		case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		case v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
			issues[read.stream] = issue
		default:
			return unavailable(issue), nil
		}
	}
	if len(issues) == 2 {
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	}
	out := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: site}
	for _, stream := range []string{contactsStream, ordersStream} {
		access := &v1.ResourceAccess{Id: stream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
		if issue := issues[stream]; issue != nil {
			access.Availability, access.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, issue
		}
		out.ImportStreams = append(out.ImportStreams, access)
	}
	return out, nil
}
