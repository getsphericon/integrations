// Package square imports the customers and paid orders of a Square seller and receives the events of
// their payments, refunds and orders.
package square

import (
	"bytes"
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

//go:embed square.png
var logo string

const (
	ID              = "square"
	SettingsVersion = 1

	customersStream = "customers"
	ordersStream    = "orders"
	ordersTopic     = "orders"

	tokenSetting       = "accessToken"
	environmentSetting = "environment"
	keySetting         = "signatureKey"

	production = "https://connect.squareup.com"
	sandbox    = "https://connect.squareupsandbox.com"
	// A sandbox seller's account is kept apart from a live one by this prefix.
	sandboxPrefix = "sandbox-"

	apiVersion      = "2026-12-16"
	maxResponseSize = 8 << 20
)

var errResponse = errors.New("invalid Square response")

type Adapter struct {
	client http.Client
}

// New takes the client that calls Square's API. The optional client supplies the transport for
// controlled fixtures or operator policy.
func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The access token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Square", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryCommerce()},
		RequestHeaders: []string{signatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signatureKey":{"type":"string","title":"Signature key","description":"Only for a webhook subscription you make by hand: its signature key. Turning Orders on makes the subscription and reads the key for you.","maxLength":255,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ordersTopic, DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{
				{Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
					ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour)},
				{Id: ordersStream, DisplayName: "Orders", Reader: v1.ImportReader_IMPORT_READER_ORDERS, SyncModes: []string{"backfill"}, LiveTopicId: ordersTopic,
					ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute)},
			},
		},
		Description:      "Connect a Square seller account to import customer and order data and react to paid orders.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/square",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an application", Body: "In the Square Developer Console, sign in as the seller and create an application for your own account."},
			{Title: "Copy the access token", Body: "On the application's Credentials page copy the access token, the Production one for real sales or the Sandbox one for testing, and choose the same environment here. The token gives full access to the account, so treat it as a password. Only reads and the webhook subscription are made with it."},
			{Title: "Choose what to import", Body: "Customers and past orders of every location are imported. Square records only who unsubscribed from its marketing emails, so nobody is imported as subscribed. A sale with no customer, email or recipient to name is left out."},
			{Title: "Receive paid orders", Body: "Turn on Orders. The webhook subscription is created in your application for you."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["accessToken"],"properties":{"accessToken":{"type":"string","title":"Access token","description":"The access token of your own application, from its Credentials page.","minLength":1,"maxLength":255,"writeOnly":true},"environment":{"type":"string","title":"Environment","description":"The environment the access token belongs to.","enum":["production","sandbox"],"default":"production"}}}`,
	}
}

type seller struct{ base, prefix, token string }

func sellerOf(credentials map[string]string) (seller, bool) {
	s := seller{token: strings.TrimSpace(credentials[tokenSetting])}
	switch credentials[environmentSetting] {
	case "", "production":
		s.base = production
	case "sandbox":
		s.base, s.prefix = sandbox, sandboxPrefix
	default:
		return seller{}, false
	}
	return s, s.token != ""
}

// call sends one request and decodes a successful answer into output. The error is set only when the
// context ended. A caller that reads one record takes a 404 by its status.
func (a *Adapter) call(ctx context.Context, s seller, method, path string, query url.Values, input, output any) (int, v1.CheckIssue, error) {
	const unavailable = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, unavailable, errResponse
		}
		body = bytes.NewReader(payload)
	}
	target := s.base + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, unavailable, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Square-Version", apiVersion)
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
		if err != nil || len(content) > maxResponseSize || !json.Valid(content) || (output != nil && json.Unmarshal(content, output) != nil) {
			return status, unavailable, ctx.Err()
		}
		return status, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	case status == http.StatusUnauthorized:
		return status, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, nil
	case status == http.StatusForbidden:
		return status, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
	case status == http.StatusTooManyRequests:
		return status, v1.CheckIssue_CHECK_ISSUE_THROTTLED, nil
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		// The same request would be refused again.
		return status, v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED, nil
	default:
		return status, unavailable, nil
	}
}
