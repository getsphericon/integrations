// Package squarespace imports the contacts and paid orders of a Squarespace site.
package squarespace

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
	// Squarespace refuses a request without a User-Agent.
	userAgent       = "Sphericon"
	maxResponseSize = 8 << 20
)

var errResponse = errors.New("invalid Squarespace response")

type Adapter struct {
	client http.Client
}

// New takes the client that calls Squarespace's API. The optional client supplies the transport for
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
			{Title: "Generate an API key", Body: "In the site, open Settings, Advanced, Developer API Keys and generate a key with the Orders, Transactions and Contacts permissions, each Read Only. Copy it at once, it is shown once."},
			{Title: "Choose what to import", Body: "Import the contacts with their marketing consent, and past orders. Squarespace also marks as accepting marketing the people the site owner added or imported that way, and does not tell them apart, so they are imported as subscribed. New orders are read again periodically: Squarespace sends no live events to an API key."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A key of the site with read-only access to Orders, Transactions and Contacts.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

// call reads from the site's API and decodes a successful answer into output. The error is set only
// when the context ended.
func (a *Adapter) call(ctx context.Context, key, path string, query url.Values, output any) (v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	target := apiURL + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return unavailable, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", userAgent)
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
		if err != nil || len(content) > maxResponseSize || json.Unmarshal(content, output) != nil {
			return unavailable, ctx.Err()
		}
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	case http.StatusBadRequest, http.StatusNotFound:
		// The same request would be refused again.
		return v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil
	default:
		return unavailable, nil
	}
}

func keyOf(credentials map[string]string) string { return strings.TrimSpace(credentials[keySetting]) }

// website is the id of the one site the key belongs to.
func (a *Adapter) website(ctx context.Context, key string) (string, v1.CheckIssue, error) {
	var reply struct{ ID string }
	issue, err := a.call(ctx, key, "/1.0/authorization/website", nil, &reply)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && reply.ID == "" {
		issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
	return reply.ID, issue, err
}

// CheckConnection names the site by its id, which stays the same when the key is replaced, and reads
// what each stream reads.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	unavailable := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		access := v1.CheckState_CHECK_STATE_UNKNOWN
		if issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS || issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
			access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}
	}
	key := keyOf(req.GetCredentials())
	if key == "" {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	site, issue, err := a.website(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return unavailable(issue), nil
	}
	issues := map[string]v1.CheckIssue{}
	for _, read := range [...]struct {
		stream, path string
		query        url.Values
	}{
		{contactsStream, "/v1/contacts", url.Values{"pageSize": {"1"}}},
		{ordersStream, "/1.0/commerce/orders", nil},
		{ordersStream, "/1.0/commerce/transactions", nil},
	} {
		issue, err := a.call(ctx, key, read.path, read.query, new(json.RawMessage))
		if err != nil {
			return nil, err
		}
		switch issue {
		case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		case v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
			issues[read.stream] = issue
		default:
			return unavailable(issue), nil
		}
	}
	if len(issues) == 2 {
		return unavailable(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED), nil
	}
	out := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: site}
	for _, stream := range []string{contactsStream, ordersStream} {
		access := &v1.ResourceAccess{Id: stream, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
		if issue := issues[stream]; issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			access.Availability, access.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, issue
		}
		out.ImportStreams = append(out.ImportStreams, access)
	}
	return out, nil
}
