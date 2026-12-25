// Package insales imports the customers and paid orders of an InSales store and receives its order
// webhooks.
package insales

import (
	"bytes"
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

//go:embed insales.png
var logo string

const (
	ID              = "insales"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"
	ordersTopic     = "orders"

	shopSetting     = "shop"
	idSetting       = "apiId"
	passwordSetting = "apiPassword"
	tokenSetting    = "webhookToken"

	maxResponseSize = 16 << 20
)

var (
	// Only a shop's own host below the service's domain, so that the key goes nowhere else.
	shopHost    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.myinsales\.ru$`)
	errResponse = errors.New("invalid InSales response")
)

type Adapter struct {
	client http.Client
}

// New takes the client that calls the store's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The API password must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "InSales", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:   v1.Maturity_MATURITY_BETA,
		Categories: []*v1.Category{integrations.CategoryCommerce()},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookToken":{"type":"string","title":"Webhook token","description":"Turning on Orders adds a token of its own to the webhook's address and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ordersTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: ordersTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect an InSales store to import customer and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/insales",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an access key", Body: "In the InSales admin, open Extensions (or Applications), For developers, and create a new access key. It gives an identifier and a password. Do not use your own admin login and password."},
			{Title: "Find the shop's host", Body: "Use the technical domain of the shop, which ends in .myinsales.ru, not your own domain. The example address next to the access key shows it."},
			{Title: "Choose what to import", Body: "Open the store to import customers and past orders. No marketing consent is imported: InSales does not tell a subscriber apart from a customer who was never asked."},
			{Title: "Receive paid orders", Body: "Turn on Orders. The webhooks are created in the store for you. InSales does not promise to deliver every webhook, so the changes are also read again on a schedule."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["shop","apiId","apiPassword"],"properties":{"shop":{"type":"string","title":"Shop host","description":"The technical domain of the shop, such as example.myinsales.ru, without https://.","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.myinsales\\.ru$","maxLength":255},"apiId":{"type":"string","title":"Identifier","description":"The identifier of an access key, made in the admin under Extensions, For developers.","minLength":1,"maxLength":255},"apiPassword":{"type":"string","title":"Password","description":"The password shown with that identifier.","minLength":1,"maxLength":255,"writeOnly":true}}}`,
	}
}

type shop struct{ host, id, password string }

func shopOf(credentials map[string]string) (shop, v1.CheckIssue) {
	s := shop{
		host: strings.ToLower(strings.TrimSpace(credentials[shopSetting])),
		id:   strings.TrimSpace(credentials[idSetting]), password: strings.TrimSpace(credentials[passwordSetting]),
	}
	switch {
	case !shopHost.MatchString(s.host):
		return s, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case s.id == "" || s.password == "":
		return s, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	}
	return s, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
}

// call sends one request to the shop's API and decodes a successful answer into output. The error is
// set only when the context ended. A caller that reads one record takes a 404 by its status.
func (a *Adapter) call(ctx context.Context, s shop, method, path string, query url.Values, input, output any) (int, v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, unavailable, errResponse
		}
		body = bytes.NewReader(payload)
	}
	target := "https://" + s.host + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, unavailable, errResponse
	}
	req.SetBasicAuth(s.id, s.password)
	req.Header.Set("Accept", "application/json")
	// InSales asks for the content type on every request.
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, unavailable, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		if output == nil {
			return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
		if err != nil || len(content) > maxResponseSize || json.Unmarshal(content, output) != nil {
			return status, unavailable, ctx.Err()
		}
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status == http.StatusUnauthorized:
		return status, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return status, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusTooManyRequests:
		return status, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	// No shop answers at the host, or it sends elsewhere.
	case status == http.StatusNotFound || (status >= 300 && status < 400):
		return status, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	default:
		return status, unavailable, nil
	}
}
