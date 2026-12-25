// Package paddle imports the customers of a Paddle Billing account and receives the events of its
// subscriptions and transactions.
package paddle

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

//go:embed paddle.png
var logo string

const (
	ID              = "paddle"
	SettingsVersion = 1

	customersStream = "customers"
	billingTopic    = "billing"
	keySetting      = "apiKey"
	secretSetting   = "signingSecret"

	liveKeyPrefix    = "pdl_live_apikey_"
	sandboxKeyPrefix = "pdl_sdbx_apikey_"

	liveURL    = "https://api.paddle.com"
	sandboxURL = "https://sandbox-api.paddle.com"
	// apiVersion fixes the shapes of what is read back, whatever the account's default version is.
	apiVersion      = "1"
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Paddle response")
	accountID   = regexp.MustCompile(`^slr_[a-z0-9]{26}$`)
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
		ProviderId: ID, DisplayName: "Paddle", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryPayments()},
		RequestHeaders: []string{signatureHeader},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingSecret":{"type":"string","title":"Webhook secret key","description":"Turning on the subscriptions and payments events creates the notification destination in Paddle and saves its secret. Leave this empty.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: billingTopic, DisplayName: "Subscriptions and payments"}},
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "Customers", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
			}},
		},
		Description:      "Import the customers of a Paddle Billing account and react when subscriptions start, change or are canceled, and payments succeed or fail.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/paddle",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Paddle, open Developer tools, Authentication and create an API key. Give it read access to Account, Customers, Subscriptions and Subscription history (without the last, or without write access to Notification settings, subscriptions and payments cannot be turned on), and read and write access to Notification settings. A sandbox key, which starts with pdl_sdbx_, is connected as an account of its own."},
			{Title: "Choose what to import", Body: "Import the customers of the account. Those who ticked the marketing box of Paddle Checkout are subscribed. The others receive no marketing email until you record their consent. Customers created after an import arrive with the next one."},
			{Title: "Receive events", Body: "Turn on Subscriptions and payments. The notification destination is created in Paddle for you."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"A Paddle Billing API key. Create it in Paddle under Developer tools, Authentication.","pattern":"^pdl_(live|sdbx)_apikey_","maxLength":512,"writeOnly":true}}}`,
	}
}

// host is where the key is used: Paddle keeps live and sandbox data apart, each with keys of its own.
func host(key string) (string, bool) {
	switch {
	case strings.HasPrefix(key, liveKeyPrefix):
		return liveURL, true
	case strings.HasPrefix(key, sandboxKeyPrefix):
		return sandboxURL, true
	}
	return "", false
}

// call sends one request with the key and decodes a successful answer into output. status is 0 when
// Paddle gave none. The key has a host.
func (a *Adapter) call(ctx context.Context, key, method, path string, input, output any) (status int, err error) {
	base, ok := host(key)
	if !ok {
		return http.StatusUnauthorized, nil
	}
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Paddle-Version", apiVersion)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	// Paddle refuses a key it does not know with the status of a key that lacks a permission.
	if resp.StatusCode == http.StatusForbidden && keyRefused(resp.Body) {
		return http.StatusUnauthorized, nil
	}
	if (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) && output != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output); err != nil {
			return resp.StatusCode, errResponse
		}
	}
	return resp.StatusCode, nil
}

// keyRefused says whether the refusal is of the key itself (developer.paddle.com/errors/shared).
func keyRefused(body io.Reader) bool {
	var refusal struct{ Error struct{ Code string } }
	if json.NewDecoder(io.LimitReader(body, maxResponseSize)).Decode(&refusal) != nil {
		return false
	}
	switch refusal.Error.Code {
	case "invalid_token", "authentication_malformed", "authentication_missing":
		return true
	}
	return false
}

func (a *Adapter) get(ctx context.Context, key, path string, output any) (int, error) {
	return a.call(ctx, key, http.MethodGet, path, nil, output)
}

// CheckConnection names the account by its seller id, which stays the same when the key is replaced.
// Sandbox data is named apart.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	key := req.GetCredentials()[keySetting]
	if _, ok := host(key); !ok {
		return billing.Unavailable(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	var account struct{ Data struct{ ID string } }
	for _, read := range []struct {
		path   string
		output any
	}{{"/account", &account}, {"/customers?per_page=1", &struct{}{}}} {
		status, err := a.get(ctx, key, read.path, read.output)
		if err != nil {
			return nil, err
		}
		if issue := billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return billing.Unavailable(issue), nil
		}
	}
	id := account.Data.ID
	if !accountID.MatchString(id) {
		return nil, errResponse
	}
	if strings.HasPrefix(key, sandboxKeyPrefix) {
		id += ":sandbox"
	}
	// A key that may not manage destinations still imports.
	topic := &v1.ResourceAccess{Id: billingTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	status, err := a.get(ctx, key, "/notification-settings?per_page=1", &struct{}{})
	if err != nil {
		return nil, err
	}
	if issue := billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		topic.Availability, topic.Issue = billing.Unavailable(issue).GetAccess(), issue
	} else {
		// Turning the topic on writes destinations, and updates are told by the subscription's history.
		// Neither permission can be tried without doing something, so the key's permissions are asked
		// for.
		var root struct {
			Data struct {
				Caller struct{ Permissions []string }
			}
		}
		status, err := a.get(ctx, key, "/", &root)
		if err != nil {
			return nil, err
		}
		issue := billing.StatusIssue(status)
		if issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && slices.ContainsFunc([]string{historyPermission, destinationPermission}, func(needed string) bool {
			return !slices.Contains(root.Data.Caller.Permissions, needed)
		}) {
			issue = v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			topic.Availability, topic.Issue = billing.Unavailable(issue).GetAccess(), issue
		}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: id, SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}
