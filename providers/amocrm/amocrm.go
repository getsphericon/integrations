// Package amocrm imports the contacts of an amoCRM account, also sold as Kommo, and receives the
// changes of its deals.
package amocrm

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed amocrm.png
var logo string

const (
	ID              = "amocrm"
	SettingsVersion = 1

	contactsStream = "contacts"
	dealsTopic     = "deals"
	domainSetting  = "domain"
	tokenSetting   = "accessToken"
	webhookToken   = "webhookToken"
)

var (
	errResponse = errors.New("invalid amoCRM response")

	// domainName is an account's host. The token goes to it, so no other host is taken.
	domainName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}\.(amocrm\.ru|amocrm\.com|kommo\.com)$`)
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) *Adapter {
	// An account that was renamed or moved answers from another address.
	return &Adapter{service: exchange.New(client, exchange.EnteredAddress(), exchange.Explain(explain))}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "amoCRM", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCRM()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on Deals adds a token of its own to the webhook's address and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: dealsTopic, DisplayName: "Deals"}},
			ImportStreams: []*v1.ImportStream{{
				Id: contactsStream, DisplayName: "Contacts", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the contacts of an amoCRM or Kommo account and react when its deals are created, change stage, or are won or lost.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/amocrm",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a private integration", Body: "Sign in as an administrator of the account, open the integrations marketplace and create a private integration. On its Keys and scopes tab, generate a long-lived token and copy it at once: it is shown once. It expires on the date you choose, after which a new one is needed. The integration needs access rights to the contacts, deals and webhooks. On an ordinary account, amoCRM may ask you to accept its terms on technical support first."},
			{Title: "Choose what to import", Body: "Open the account's contacts and choose the fields to import. amoCRM records no marketing consent, so a contact is imported and receives no marketing email. Dates are not imported. Keeping contacts up to date needs API filtering, an add-on of the subscription: without it only the full import works."},
			{Title: "Receive deal events", Body: "Turn on Deals. The webhook is created in the account for you, which needs a plan that includes webhooks. An event is about the deal's main contact, who needs an email address. amoCRM turns a webhook off after many failed deliveries; turning Deals off and on restores it."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["domain","accessToken"],"properties":{"domain":{"type":"string","title":"Account address","description":"The address of your account, such as example.amocrm.ru or example.kommo.com, without https://.","maxLength":255},"accessToken":{"type":"string","title":"Long-lived token","description":"Generate it on the Keys and scopes tab of your private integration.","minLength":1,"maxLength":4096,"writeOnly":true}}}`,
	}
}

type account struct{ host, token string }

func accountOf(credentials map[string]string) (account, bool) {
	acc := account{host: strings.ToLower(strings.TrimSpace(credentials[domainSetting])), token: strings.TrimSpace(credentials[tokenSetting])}
	return acc, domainName.MatchString(acc.host) && acc.token != ""
}

// explain reads what a status means at amoCRM alone.
func explain(answer exchange.Answer) *v1.Issue {
	// The subscription of the account ran out.
	if answer.Status == http.StatusPaymentRequired {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return nil
}

func unavailable() *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}

// call sends one request with the account's token and decodes a successful answer into output.
// An answer with status 204 has nothing to decode.
func (a *Adapter) call(ctx context.Context, acc account, method, path string, query url.Values, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(acc.token).SetQueryParamsFromValues(query)
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, "https://"+acc.host+path, output)
}

type accountInfo struct {
	ID       int64
	Currency string
}

// info reads the account the token opens.
func (a *Adapter) info(ctx context.Context, acc account) (accountInfo, *v1.Issue, error) {
	var info accountInfo
	answer, err := a.call(ctx, acc, http.MethodGet, "/api/v4/account", nil, nil, &info)
	if err != nil || answer.Issue != nil {
		return info, answer.Issue, err
	}
	if answer.Status != http.StatusOK || info.ID <= 0 {
		return info, unavailable(), errResponse
	}
	return info, nil, nil
}

// bound opens the account of the settings and makes sure it is the connected one.
func (a *Adapter) bound(ctx context.Context, credentials map[string]string, id string) (account, accountInfo, *v1.Issue, error) {
	acc, ok := accountOf(credentials)
	if !ok {
		return acc, accountInfo{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	info, issue, err := a.info(ctx, acc)
	if err == nil && issue == nil && strconv.FormatInt(info.ID, 10) != id {
		issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return acc, info, issue, err
}

func accessState(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	default:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
}

// CheckConnection names the account by its id, which stays the same when the token is replaced or the
// account renamed, and reads the contacts and the webhooks.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	acc, ok := accountOf(req.GetCredentials())
	if !ok {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	info, issue, err := a.info(ctx, acc)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.CheckConnectionResponse{Access: accessState(issue), Issue: issue}, nil
	}
	out := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: strconv.FormatInt(info.ID, 10)}
	for _, resource := range []struct {
		path, id string
		query    url.Values
		list     *[]*v1.ResourceAccess
	}{
		{"/api/v4/contacts", contactsStream, url.Values{"limit": {"1"}}, &out.ImportStreams},
		{"/api/v4/webhooks", dealsTopic, nil, &out.SubscriptionTopics},
	} {
		reply, err := a.call(ctx, acc, http.MethodGet, resource.path, resource.query, nil, nil)
		if err != nil {
			return nil, err
		}
		*resource.list = append(*resource.list, &v1.ResourceAccess{Id: resource.id, Availability: accessState(reply.Issue), Issue: reply.Issue})
	}
	return out, nil
}
