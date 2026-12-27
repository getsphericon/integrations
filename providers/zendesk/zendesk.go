// Package zendesk imports the end users of a Zendesk account and receives the changes of its tickets
// through a webhook it creates.
package zendesk

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed zendesk.png
var logo string

const (
	ID              = "zendesk"
	SettingsVersion = 1

	usersStream         = "users"
	subdomainSetting    = "subdomain"
	clientIDSetting     = "clientId"
	clientSecretSetting = "clientSecret"
	signingSetting      = "signingSecret"

	// readScope is all the adapter reads with: end users, listed and one at a time.
	readScope = "users:read"
	// tokenSeconds is the shortest life Zendesk gives a token: each operation asks for its own.
	tokenSeconds    = 300
	maxResponseSize = 16 << 20
)

var (
	errResponse = errors.New("invalid Zendesk response")
	// subdomainLabel is one DNS label, so that the credential goes to a host under zendesk.com only.
	subdomainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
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
	// The client secret and the token must never be forwarded to a redirect destination.
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Adapter{client: copy, now: time.Now}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "Zendesk", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:       v1.Maturity_MATURITY_BETA,
		Categories:     []*v1.Category{integrations.CategorySupport()},
		RequestHeaders: signature.RequestHeaders(),
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode:                   v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
				NotificationReferences: true,
				SettingsSchemaJson:     `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"signingSecret":{"type":"string","title":"Webhook signing secret","description":"Turning on the Tickets subscription creates the webhook in Zendesk and saves its secret. Leave this empty.","minLength":1,"maxLength":256,"writeOnly":true}}}`,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: ticketsTopic, DisplayName: "Tickets"}},
			ImportStreams: []*v1.ImportStream{{
				Id: usersStream, DisplayName: "End users", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(time.Hour),
			}},
		},
		Description:      "Import the end users of a Zendesk account and react when their tickets are opened or solved.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/zendesk",
		SetupSections: []*v1.SetupSection{
			{Title: "Create an OAuth client", Body: "In Zendesk Admin Center, open Apps and integrations, APIs, OAuth clients and create a confidential client. If you limit its allowed scopes, include users:read, and webhooks:read and webhooks:write for the ticket events. Copy the identifier and the secret, which is shown once. The client acts as the person who creates it, who must stay an administrator."},
			{Title: "Choose what to import", Body: "End users with an email address or a phone number are imported. Agents, deleted and suspended users are left out. An imported person receives no marketing email without a recorded consent."},
			{Title: "Receive ticket events", Body: "Turn on the Tickets subscription. It creates a webhook of the Ticket created and Ticket status changed events in your account, and turning it off removes that webhook. A trial account has at most ten webhooks."},
		},
		AccountSchemaJson: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["subdomain","clientId","clientSecret"],"properties":{` +
			`"subdomain":{"type":"string","title":"Subdomain","description":"The first part of your Zendesk address: for example.zendesk.com, enter example.","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"},` +
			`"clientId":{"type":"string","title":"OAuth client identifier","description":"The Identifier of a confidential OAuth client, in Admin Center under Apps and integrations, APIs, OAuth clients.","minLength":1,"maxLength":256},` +
			`"clientSecret":{"type":"string","title":"OAuth client secret","description":"The Secret of the same OAuth client, shown once when the client is saved.","minLength":1,"maxLength":512,"writeOnly":true}}}`,
	}
}

// session is one account's address and a token of its own.
type session struct{ origin, token string }

// authorize exchanges the client's secret for a short-lived token of the scope by the client
// credentials grant.
func (a *Adapter) authorize(ctx context.Context, credentials map[string]string, scope string) (session, *v1.Issue, error) {
	subdomain, id, secret := credentials[subdomainSetting], credentials[clientIDSetting], credentials[clientSecretSetting]
	if !subdomainLabel.MatchString(subdomain) || id == "" || secret == "" {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	s := session{origin: "https://" + subdomain + ".zendesk.com"}
	var answer struct {
		Token string `json:"access_token"`
		Error string
	}
	status, err := a.send(ctx, s, http.MethodPost, "/oauth/tokens", map[string]any{
		"grant_type": "client_credentials", "client_id": id, "client_secret": secret, "scope": scope, "expires_in": tokenSeconds,
	}, &answer)
	if err != nil {
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, err
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		if answer.Token == "" {
			return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		s.token = answer.Token
		return s, nil, nil
	case http.StatusBadRequest:
		if answer.Error == "invalid_scope" {
			return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, nil
		}
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	case http.StatusNotFound:
		// No account has the subdomain.
		return session{}, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	default:
		return session{}, statusIssue(status), nil
	}
}

// send sends one request and decodes the answer into output. status is 0 when Zendesk gave none. A
// refusal is decoded as far as it goes.
func (a *Adapter) send(ctx context.Context, s session, method, path string, input, output any) (status int, err error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return 0, errResponse
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.origin+path, body)
	if err != nil {
		return 0, errResponse
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(output)
	succeeded := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated
	if decodeErr != nil && succeeded {
		return resp.StatusCode, errResponse
	}
	return resp.StatusCode, nil
}

func statusIssue(status int) *v1.Issue {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// CheckConnection names the account by its subdomain, which stays the same when the client is
// replaced. Zendesk's API names no id of an account.
func (a *Adapter) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	s, issue, err := a.authorize(ctx, req.GetCredentials(), readScope)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return unavailable(issue), nil
	}
	var me struct {
		User struct {
			ID   int64
			Role string
		}
	}
	status, err := a.send(ctx, s, http.MethodGet, "/api/v2/users/me", nil, &me)
	if err != nil {
		return nil, err
	}
	switch issue := statusIssue(status); {
	case issue != nil:
		return unavailable(issue), nil
	// Zendesk answers a request it takes for nobody's with a user without an id.
	case me.User.ID <= 0:
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	// Only an administrator may export the users.
	case !strings.EqualFold(me.User.Role, "admin"):
		return unavailable(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}), nil
	}
	// A client limited to reading users still imports them.
	topic := &v1.ResourceAccess{Id: ticketsTopic, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	// Access is proven by now, so a failure of this request is the topic's alone: issue says which.
	part, cancel := partOf(ctx)
	defer cancel()
	_, issue, _ = a.authorize(part, req.GetCredentials(), webhookScope)
	if issue != nil {
		refused := unavailable(issue)
		topic.Availability, topic.Issue = refused.GetAccess(), issue
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: req.GetCredentials()[subdomainSetting],
		SubscriptionTopics: []*v1.ResourceAccess{topic},
	}, nil
}

// partOf gives a request half of the time that is left, so that the answer can still be sent when
// the request gets none.
func partOf(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/2)
}

func unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}
