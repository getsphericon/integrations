// Package calcom receives the bookings of a Cal.com account through a webhook it creates, and imports
// the past ones.
package calcom

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed calcom.png
var logo string

const (
	ID              = "calcom"
	SettingsVersion = 1

	bookingsTopic  = "bookings"
	bookingsStream = "bookings"
	keySetting     = "apiKey"
	secretSetting  = "webhookSecret"

	// Self-hosted Cal.com serves an older API without the listing the import reads, so only the hosted one
	// is reached.
	apiOrigin       = "https://api.cal.com"
	maxResponseSize = 16 << 20
	// Each version names the form of one endpoint's answers.
	listVersion       = "2026-05-01"
	bookingVersion    = "2026-02-25"
	eventTypeVersion  = "2026-06-12"
	webhookPayload    = "2021-10-20"
	webhookPageLength = 250
)

var (
	errResponse  = errors.New("invalid Cal.com response")
	webhookID    = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
	webhookKinds = []string{created, seatAcceptedTrigger, rescheduledTrigger, cancelledTrigger, noShowTrigger}
)

type Adapter struct {
	client http.Client
}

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
		ProviderId: ID, DisplayName: "Cal.com", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryScheduling()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"webhookSecret":{"type":"string","title":"Webhook secret","description":"Turning on the Bookings subscription creates the webhook in Cal.com with a secret of its own and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: bookingsTopic, DisplayName: "Bookings"}},
			ImportStreams: []*v1.ImportStream{{
				Id: bookingsStream, DisplayName: "Past bookings", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
			}},
		},
		Description:      "React when a meeting is booked, rescheduled, canceled or missed in Cal.com, and import the past bookings.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/calcom",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Cal.com, open Settings, Security, API keys and create a key. Only the hosted Cal.com at cal.com is supported."},
			{Title: "Receive bookings", Body: "Turn on the Bookings subscription. It creates a webhook of your own account, which receives the bookings of your own event types, not those of team event types, and turning it off removes that webhook. A booking records no marketing consent. The answers to your booking questions are not read."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"Starts with cal_. Create it in Cal.com under Settings, Security, API keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

func issueOf(status int) v1.CheckIssue {
	switch {
	case status >= 200 && status < 300:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case status == http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	// A conflict, as of a webhook already at the address that the list does not show, takes the Member.
	case status == http.StatusBadRequest, status == http.StatusConflict:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case status == http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// call sends one request and decodes the data of a successful answer into output. status is 0 when
// Cal.com gave none. A refusal's text can repeat the request, so it is not read.
func (a *Adapter) call(ctx context.Context, key, version, method, path string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiOrigin+path, body)
	if err != nil {
		return 0, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if version != "" {
		req.Header.Set("cal-api-version", version)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || output == nil {
		return resp.StatusCode, nil
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output) != nil {
		return resp.StatusCode, errResponse
	}
	return resp.StatusCode, nil
}

type profile struct {
	UUID  string
	Email string
}

func (a *Adapter) me(ctx context.Context, key string) (profile, v1.CheckIssue, error) {
	var answer struct{ Data profile }
	status, err := a.call(ctx, key, "", http.MethodGet, "/v2/me", nil, &answer)
	if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return profile{}, issueOf(status), err
	}
	if answer.Data.UUID == "" {
		return profile{}, 0, errResponse
	}
	return answer.Data, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// CheckConnection names the account by its user's UUID, which stays the same when the key is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return refused(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	user, issue, err := a.me(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(id, version, path string) *v1.ResourceAccess {
		status, err := a.call(ctx, key, version, http.MethodGet, path, nil, nil)
		issue := issueOf(status)
		if err != nil {
			issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		}
		return &v1.ResourceAccess{Id: id, Availability: access(issue), Issue: issue}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: user.UUID,
		SubscriptionTopics: []*v1.ResourceAccess{probe(bookingsTopic, "", "/v2/webhooks?take=1")},
		ImportStreams:      []*v1.ResourceAccess{probe(bookingsStream, listVersion, "/v2/bookings?limit=1")},
	}, nil
}

func access(issue v1.CheckIssue) v1.CheckState {
	switch issue {
	case v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.CheckIssue_CHECK_ISSUE_THROTTLED, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}

type webhook struct {
	ID         json.RawMessage `json:"id"`
	Subscriber string          `json:"subscriberUrl"`
	Secret     string          `json:"secret"`
}

// name is the webhook's id as it stands in a path, whether Cal.com wrote it as a string or a number.
func (w webhook) name() string {
	var id string
	if json.Unmarshal(w.ID, &id) != nil {
		id = string(w.ID)
	}
	if !webhookID.MatchString(id) {
		return ""
	}
	return id
}

func (a *Adapter) webhooksAt(ctx context.Context, key, address string) ([]webhook, v1.CheckIssue, error) {
	var found []webhook
	for skip := 0; ; skip += webhookPageLength {
		var page struct{ Data []webhook }
		query := url.Values{"take": {strconv.Itoa(webhookPageLength)}, "skip": {strconv.Itoa(skip)}}
		status, err := a.call(ctx, key, "", http.MethodGet, "/v2/webhooks?"+query.Encode(), nil, &page)
		if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issueOf(status), err
		}
		for _, hook := range page.Data {
			if hook.Subscriber != address {
				continue
			}
			if hook.name() == "" {
				return nil, 0, errResponse
			}
			found = append(found, hook)
		}
		if len(page.Data) < webhookPageLength {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
}

// SetTopicSubscription keeps one webhook of the booking events at the address, signed with the secret
// it returns, or removes it. Cal.com takes one webhook of a user for an address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != bookingsTopic {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return answered(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	hooks, issue, err := a.webhooksAt(ctx, key, req.GetUrl())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if !req.GetActive() {
		for _, hook := range hooks {
			status, err := a.call(ctx, key, "", http.MethodDelete, "/v2/webhooks/"+hook.name(), nil, nil)
			if err != nil {
				return nil, err
			}
			if status != http.StatusNotFound && issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return answered(issueOf(status))
			}
		}
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
	}
	secret := req.GetVerificationSettings()[secretSetting]
	if secret == "" {
		secret = rand.Text()
	}
	method, path := http.MethodPost, "/v2/webhooks"
	if len(hooks) != 0 {
		method, path = http.MethodPatch, "/v2/webhooks/"+hooks[0].name()
	}
	// Written on every call, which also turns a deactivated webhook on and sets a secret changed in Cal.com
	// back.
	status, err := a.call(ctx, key, "", method, path, map[string]any{
		"active": true, "subscriberUrl": req.GetUrl(), "triggers": webhookKinds, "secret": secret, "version": webhookPayload,
	}, nil)
	if err != nil {
		return nil, err
	}
	return &v1.TopicSubscriptionResponse{Issue: issueOf(status), VerificationSettings: map[string]string{secretSetting: secret}}, nil
}
