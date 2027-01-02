// Package calcom receives the bookings of a Cal.com account through a webhook it creates, and imports
// the past ones.
package calcom

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"github.com/samber/lo"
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
	apiOrigin = "https://api.cal.com"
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
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Callbacks: adapter, Connection: adapter, ImportStreams: adapter, Topics: adapter, Notifications: adapter}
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
				AddressSecretSetting:   secretSetting,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: bookingsTopic, DisplayName: "Bookings"}},
			ImportStreams: []*v1.ImportStream{{
				Id: bookingsStream, DisplayName: "Past bookings", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
			}},
		},
		Description:      "React when a meeting is booked, rescheduled, canceled or missed in Cal.com, and import the past bookings.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/calcom",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Cal.com, open Settings, find API keys and create a key. Only the hosted Cal.com at cal.com is supported."},
			{Title: "Receive bookings", Body: "Turn on the Bookings subscription. It creates a webhook of your own account, which receives the bookings of your own event types, not those of team event types, and turning it off removes that webhook. A booking records no marketing consent. The answers to your booking questions are not read."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"Starts with cal_. Create it in the settings of Cal.com, under API keys.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// call sends one request with the account's key and decodes a successful answer into output. version
// is empty for an endpoint that takes none.
func (a *Adapter) call(ctx context.Context, key, version, method, path string, input, output any) (exchange.Answer, error) {
	request := a.service.Request(ctx).SetAuthToken(key)
	if version != "" {
		request.SetHeader("cal-api-version", version)
	}
	if input != nil {
		request.SetBody(input)
	}
	return a.service.Do(request, method, apiOrigin+path, output)
}

type profile struct {
	UUID  string `exchange:"required"`
	Email string
}

func (a *Adapter) me(ctx context.Context, key string) (profile, *v1.Issue, error) {
	var answer struct{ Data profile }
	got, err := a.call(ctx, key, "", http.MethodGet, "/v2/me", nil, &answer)
	if err != nil || got.Issue != nil {
		return profile{}, got.Issue, err
	}
	return answer.Data, nil, nil
}

// CheckConnection names the account by its user's UUID, which stays the same when the key is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if key == "" {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	user, issue, err := a.me(ctx, key)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return refused(issue), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(id, version, path string) *v1.ResourceAccess {
		var page struct {
			Data []json.RawMessage `exchange:"required"`
		}
		answer, err := a.call(ctx, key, version, http.MethodGet, path, nil, &page)
		issue := answer.Issue
		if err != nil {
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
		return &v1.ResourceAccess{Id: id, Availability: access(issue), Issue: issue}
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: user.UUID,
		SubscriptionTopics: []*v1.ResourceAccess{probe(bookingsTopic, "", "/v2/webhooks?take=1")},
		ImportStreams:      []*v1.ResourceAccess{probe(bookingsStream, listVersion, "/v2/bookings?limit=1")},
	}, nil
}

func access(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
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

// SetTopicSubscription keeps one webhook of the booking events at the address, signed with the secret
// of the address, or removes it. Cal.com takes one webhook of a user for an address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != bookingsTopic {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if key == "" {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	// Written on every call, which also turns a deactivated webhook on and sets a secret changed in Cal.com
	// back.
	write := func(ctx context.Context, method, path string) (exchange.Answer, error) {
		return a.call(ctx, key, "", method, path, map[string]any{
			"active": true, "subscriberUrl": req.GetUrl(), "triggers": webhookKinds,
			"secret": req.GetVerificationSettings()[secretSetting], "version": webhookPayload,
		}, nil)
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		List: webhooks.Pages(func(ctx context.Context, number int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			var page struct {
				Data []webhook `exchange:"required"`
			}
			query := url.Values{"take": {strconv.Itoa(webhookPageLength)}, "skip": {strconv.Itoa((number - 1) * webhookPageLength)}}
			answer, err := a.call(ctx, key, "", http.MethodGet, "/v2/webhooks?"+query.Encode(), nil, &page)
			if err != nil || answer.Issue != nil {
				return nil, false, answer, err
			}
			hooks := lo.Map(page.Data, func(row webhook, _ int) webhooks.Hook {
				return webhooks.Hook{ID: row.name(), Address: row.Subscriber, State: webhooks.Outdated}
			})
			return hooks, len(page.Data) == webhookPageLength, answer, nil
		}),
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := write(ctx, http.MethodPost, "/v2/webhooks")
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return write(ctx, http.MethodPatch, "/v2/webhooks/"+hook.ID)
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, key, "", http.MethodDelete, "/v2/webhooks/"+hook.ID, nil, nil)
		},
	})
}
