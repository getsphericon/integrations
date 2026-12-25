// Package calendly receives the bookings of a Calendly account's meetings through a webhook it creates,
// and imports the past ones.
package calendly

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
)

//go:embed calendly.png
var logo string

const (
	ID              = "calendly"
	SettingsVersion = 1

	meetingsTopic  = "meetings"
	meetingsStream = "meetings"
	tokenSetting   = "accessToken"
	signingSetting = "signingKey"

	apiOrigin       = "https://api.calendly.com"
	maxResponseSize = 16 << 20
	// upgradeRefusal is what Calendly answers when the organization's plan lacks a feature.
	upgradeRefusal = "Please upgrade to a paid Calendly account."
)

var (
	errResponse = errors.New("invalid Calendly response")
	resourceID  = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

type Adapter struct {
	client http.Client
	now    func() time.Time
}

func New(client *http.Client) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	// The access token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy, now: time.Now}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Calendly", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategoryScheduling()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				SettingsSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingKey":{"type":"string","title":"Webhook signing key","description":"Turning on the Meetings subscription creates the webhook in Calendly with a key of its own and saves it. Leave this empty.","minLength":16,"maxLength":128,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: meetingsTopic, DisplayName: "Meetings"}},
			ImportStreams: []*v1.ImportStream{{
				Id: meetingsStream, DisplayName: "Past meetings", Reader: v1.ImportReader_IMPORT_READER_EVENTS, SyncModes: []string{"backfill"},
			}},
		},
		Description:      "React when a meeting is booked, rescheduled, canceled or missed in Calendly, and import the past meetings.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/calendly",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a personal access token", Body: "In Calendly, open your profile menu, Developer, Personal access tokens, and create a token with the scopes users:read, organizations:read, scheduled_events:read, webhooks:read and webhooks:write."},
			{Title: "Whose meetings are read", Body: "The token of an organization owner or admin reads the meetings of the whole organization. The token of any other member reads that member's own meetings."},
			{Title: "Receive meetings", Body: "Turn on the Meetings subscription. It creates a webhook in your account, and turning it off removes that webhook. A booking records no marketing consent. The answers to your booking questions are not read."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["accessToken"],"properties":{"accessToken":{"type":"string","title":"Personal access token","description":"Create it in Calendly under Developer, Personal access tokens.","minLength":1,"maxLength":4096,"writeOnly":true}}}`,
	}
}

// answer is what Calendly said to one request. status is 0 when it gave no answer.
type answer struct {
	status  int
	message string
}

func (a answer) issue() v1.CheckIssue {
	switch {
	case a.status >= 200 && a.status < 300:
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	case a.status == http.StatusUnauthorized:
		return v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	case a.status == http.StatusForbidden && a.message == upgradeRefusal, a.status == http.StatusBadRequest,
		// A webhook is already at the address, which the Member has to remove.
		a.status == http.StatusConflict:
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
	case a.status == http.StatusForbidden:
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	case a.status == http.StatusTooManyRequests:
		return v1.CheckIssue_CHECK_ISSUE_THROTTLED
	default:
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
	}
}

// call sends one request and decodes a successful answer into output. Calendly's error texts can
// repeat the request, so only the message of a refusal is compared and none is passed on.
func (a *Adapter) call(ctx context.Context, token, method, path string, input, output any) (answer, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return answer{}, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiOrigin+path, body)
	if err != nil {
		return answer{}, errResponse
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return answer{}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	result := answer{status: resp.StatusCode}
	reader := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var refusal struct{ Message string }
		// An answer without a message is judged by its status alone.
		_ = reader.Decode(&refusal)
		result.message = refusal.Message
		return result, nil
	}
	if output != nil && reader.Decode(output) != nil {
		return result, errResponse
	}
	return result, nil
}

// last is the id a resource's URI ends with.
func last(uri string) string {
	id := uri[strings.LastIndexByte(uri, '/')+1:]
	if !resourceID.MatchString(id) {
		return ""
	}
	return id
}

// owner is whose meetings are read: the organization, or the member alone.
type owner struct {
	user, organization string // Resource URIs.
	whole              bool   // The whole organization is read.
	admin              bool   // The token's holder is an owner or admin now.
}

// refused tells whether the holder lost the role the organization is read with.
func (o owner) refused() bool { return o.whole && !o.admin }

func (o owner) accountID() string {
	if o.whole {
		return last(o.organization)
	}
	return last(o.user)
}

// filter names the owner as the API's lists do.
func (o owner) filter() url.Values {
	if o.whole {
		return url.Values{"organization": {o.organization}}
	}
	return url.Values{"user": {o.user}}
}

// owner reads whose meetings the token reads. An account keeps what it was bound to, whatever the role
// has become; a new one takes the organization when the role allows it.
func (a *Adapter) owner(ctx context.Context, token, bound string) (owner, v1.CheckIssue, error) {
	var me struct {
		Resource struct {
			URI          string
			Organization string `json:"current_organization"`
		}
	}
	got, err := a.call(ctx, token, http.MethodGet, "/users/me", nil, &me)
	if err != nil || got.issue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return owner{}, got.issue(), err
	}
	o := owner{user: me.Resource.URI, organization: me.Resource.Organization}
	if last(o.user) == "" || last(o.organization) == "" {
		return owner{}, 0, errResponse
	}
	var memberships struct {
		Collection []struct{ Role, Organization string }
	}
	query := url.Values{"user": {o.user}, "organization": {o.organization}}
	got, err = a.call(ctx, token, http.MethodGet, "/organization_memberships?"+query.Encode(), nil, &memberships)
	if err != nil || got.issue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return owner{}, got.issue(), err
	}
	for _, membership := range memberships.Collection {
		if membership.Organization == o.organization {
			o.admin = membership.Role == "owner" || membership.Role == "admin"
			o.whole = bound == last(o.organization) || (o.admin && bound != last(o.user))
			return o, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
	return owner{}, 0, errResponse
}

// CheckConnection names the organization, or the member who reads only their own meetings, which stays
// the same when the token is replaced.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	refused := func(issue v1.CheckIssue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: access(issue), Issue: issue}
	}
	token := req.GetCredentials()[tokenSetting]
	if token == "" {
		return refused(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS), nil
	}
	o, issue, err := a.owner(ctx, token, req.GetAccountId())
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return refused(issue), nil
	}
	if o.refused() {
		return refused(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED), nil
	}
	// Access is proven by now, so a failure of these requests is one resource's alone.
	probe := func(id, path string) *v1.ResourceAccess {
		got, err := a.call(ctx, token, http.MethodGet, path, nil, nil)
		issue := got.issue()
		if err != nil {
			issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		}
		return &v1.ResourceAccess{Id: id, Availability: access(issue), Issue: issue}
	}
	meetings := o.filter()
	meetings.Set("count", "1")
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: o.accountID(),
		SubscriptionTopics: []*v1.ResourceAccess{probe(meetingsTopic, "/webhook_subscriptions?"+o.webhookFilter().Encode())},
		ImportStreams:      []*v1.ResourceAccess{probe(meetingsStream, "/scheduled_events?"+meetings.Encode())},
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
