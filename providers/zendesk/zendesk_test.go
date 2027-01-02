package zendesk_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/zendesk"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	secret  = "example-signing-secret"
	address = "https://example.com/hook"
)

// The requests of the adapter.
const (
	token     = "POST /oauth/tokens"
	me        = "GET /api/v2/users/me"
	export    = "GET /api/v2/incremental/users/cursor"
	requester = "GET /api/v2/users/8447388090494"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// desk answers "METHOD /path" and keeps the requests it was sent.
type desk struct {
	answers map[string]string
	status  map[string]int
	sent    []string
	queries map[string]url.Values
	bodies  []string
}

// unexpected answers a request that the fake does not take.
func unexpected(req *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}
}

// expected says whether the request goes to the account, with the token unless it asks for one.
func expected(req *http.Request) bool {
	return req.URL.Scheme == "https" && req.URL.Host == "example.zendesk.com" &&
		(req.Method+" "+req.URL.Path == token || req.Header.Get("Authorization") == "Bearer example-token")
}

func (d *desk) RoundTrip(req *http.Request) (*http.Response, error) {
	if !expected(req) {
		d.sent = append(d.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return unexpected(req), nil
	}
	call := req.Method + " " + req.URL.Path
	d.sent = append(d.sent, call)
	if d.queries == nil {
		d.queries = map[string]url.Values{}
	}
	d.queries[call] = req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		d.bodies = append(d.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{"error":"RecordNotFound"}`
	if call == token {
		status, answer = http.StatusOK, `{"access_token":"example-token","token_type":"bearer","scope":"users:read"}`
	}
	if known, ok := d.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := d.status[call]; set != 0 {
		status = set
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a desk of its own.
func each(t *testing.T, open func() *desk, run func(t *testing.T, executor integrations.Executor, d *desk)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			d := open()
			run(t, executorOf(t, mode, &http.Client{Transport: d}), d)
		})
	}
}

func executorOf(t *testing.T, mode string, client *http.Client) integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(zendesk.New(client)))
	if mode == "grpc" {
		return integrationstest.Remote(t, registry)
	}
	return registry
}

var credentials = map[string]string{"subdomain": "example", "clientId": "example-client", "clientSecret": "example-secret"}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	return checkWithin(t.Context(), t, executor, account)
}

func checkWithin(ctx context.Context, t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return report
}

// grant is the request for a token of the scope.
func grant(scope string) string {
	return jsontest.Of(object{
		"grant_type": "client_credentials", "client_id": "example-client", "client_secret": "example-secret", "scope": scope, "expires_in": 300,
	})
}

func TestCheckConnection(t *testing.T) {
	unavailable := func(kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: kind}}
	}
	unknown := func(kind v1.IssueKind) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: kind}}
	}
	const (
		invalid = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
		denied  = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	)
	atToken, atUser := []string{token}, []string{token, me}
	for name, test := range map[string]struct {
		answers map[string]string
		status  map[string]int
		want    *v1.CheckConnectionResponse
		sent    []string
	}{
		"an administrator": {answers: map[string]string{me: `{"user":{"id":1,"role":"admin"}}`}, want: connected(v1.CheckState_CHECK_STATE_AVAILABLE, nil), sent: []string{token, me, token}},
		"an agent":         {answers: map[string]string{me: `{"user":{"id":1,"role":"agent"}}`}, want: unavailable(denied), sent: atUser},
		"nobody":           {answers: map[string]string{me: `{"user":{"id":null,"role":"end-user"}}`}, want: unavailable(invalid), sent: atUser},
		"a wrong secret":   {answers: map[string]string{token: `{"error":"invalid_client"}`}, status: map[string]int{token: 401}, want: unavailable(invalid), sent: atToken},
		"a wrong grant":    {answers: map[string]string{token: `{"error":"invalid_grant"}`}, status: map[string]int{token: 400}, want: unavailable(invalid), sent: atToken},
		"a narrow client":  {answers: map[string]string{token: `{"error":"invalid_scope"}`}, status: map[string]int{token: 400}, want: unavailable(denied), sent: atToken},
		"no such account":  {answers: map[string]string{token: `<html></html>`}, status: map[string]int{token: 404}, want: unavailable(invalid), sent: atToken},
		"no token":         {answers: map[string]string{token: `{}`}, want: unknown(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), sent: atToken},
		"a narrow token":   {status: map[string]int{me: 403}, want: unavailable(denied), sent: atUser},
		"throttled":        {status: map[string]int{me: 429}, want: unknown(v1.IssueKind_ISSUE_KIND_THROTTLED), sent: atUser},
		"down":             {answers: map[string]string{token: `{}`}, status: map[string]int{token: 503}, want: unknown(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), sent: atToken},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: test.answers, status: test.status} },
				func(t *testing.T, executor integrations.Executor, d *desk) {
					assert.Empty(t, cmp.Diff(test.want, check(t, executor, credentials), protocmp.Transform()))
					assert.Equal(t, test.sent, d.sent)
					require.NotEmpty(t, d.bodies)
					jsontest.Same(t, []byte(d.bodies[0]), grant("users:read"))
				})
		})
	}
}

// A subdomain that could name another host is never sent the secret.
func TestOnlyALabelUnderZendeskIsCalled(t *testing.T) {
	for name, account := range map[string]map[string]string{
		"no subdomain":     {"subdomain": "", "clientId": "id", "clientSecret": "secret"},
		"another site":     {"subdomain": "evil.example.com", "clientId": "id", "clientSecret": "secret"},
		"a path":           {"subdomain": "evil.example.com/", "clientId": "id", "clientSecret": "secret"},
		"a user":           {"subdomain": "a@b", "clientId": "id", "clientSecret": "secret"},
		"a fragment":       {"subdomain": "a#", "clientId": "id", "clientSecret": "secret"},
		"a hyphen first":   {"subdomain": "-a", "clientId": "id", "clientSecret": "secret"},
		"a hyphen last":    {"subdomain": "a-", "clientId": "id", "clientSecret": "secret"},
		"a capital letter": {"subdomain": "Example", "clientId": "id", "clientSecret": "secret"},
		"too long":         {"subdomain": strings.Repeat("a", 64), "clientId": "id", "clientSecret": "secret"},
		"no client":        {"subdomain": "example", "clientId": "", "clientSecret": "secret"},
		"no secret":        {"subdomain": "example", "clientId": "id", "clientSecret": ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, d *desk) {
				want := &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
				}
				assert.Empty(t, cmp.Diff(want, check(t, executor, account), protocmp.Transform()))
				assert.Empty(t, d.sent)
			})
		})
	}
}

func importRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, StreamId: "users", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

func imported(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

func TestEndUsersAreRead(t *testing.T) {
	users := `{"users":[
		{"id":7,"name":"Ada King Lovelace","email":"ada@example.com","phone":"+44 20 7946 0958","locale":"en-GB","role":"end-user","active":true,"updated_at":"2026-12-01T10:00:00Z","notes":"private"},
		{"id":8,"name":"Agent","email":"agent@example.com","role":"agent","active":true},
		{"id":9,"name":"Admin","email":"admin@example.com","role":"admin","active":true},
		{"id":10,"name":"Deleted","email":"gone@example.com","role":"end-user","active":false},
		{"id":11,"name":"Spam","email":"spam@example.com","role":"end-user","active":true,"suspended":true},
		{"id":12,"name":"Nobody","role":"end-user","active":true},
		{"id":13,"name":"Grace","phone":"+1 415 555 0100","role":"end-user","active":true}],
		"after_cursor":"next-page","end_of_stream":false}`
	each(t, func() *desk { return &desk{answers: map[string]string{export: users}} },
		func(t *testing.T, executor integrations.Executor, d *desk) {
			// An end user with no way to reach them is named; staff, deleted and suspended users are not. None has an
			// email subscription: Zendesk records no consent.
			want := &v1.ReadImportPageResponse{Checkpoint: []byte("next-page"), Operations: []*v1.ImportOperation{
				imported(&v1.Customer{ExternalId: "7", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "King Lovelace", Locale: "en-GB"}),
				{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: "12", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}}},
				imported(&v1.Customer{ExternalId: "13", Phone: "+14155550100", FirstName: "Grace"}),
			}}
			assert.Empty(t, cmp.Diff(want, read(t, executor, "", nil), protocmp.Transform()))
			assert.Equal(t, url.Values{"per_page": {"500"}, "start_time": {"0"}}, d.queries[export])
			read(t, executor, "next-page-2", nil)
			assert.Equal(t, url.Values{"per_page": {"500"}, "cursor": {"next-page-2"}}, d.queries[export])
		})
}

func TestAWindowBoundsTheExport(t *testing.T) {
	users := `{"users":[
		{"id":7,"email":"ada@example.com","role":"end-user","active":true,"updated_at":"2026-12-01T10:30:00Z"},
		{"id":8,"email":"bob@example.com","role":"end-user","active":true,"updated_at":"2026-12-01T11:00:00Z"}],
		"after_cursor":"last","end_of_stream":true}`
	each(t, func() *desk { return &desk{answers: map[string]string{export: users}} },
		func(t *testing.T, executor integrations.Executor, d *desk) {
			page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"})
			want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
				imported(&v1.Customer{ExternalId: "7", Email: "ada@example.com"}),
			}}
			assert.Empty(t, cmp.Diff(want, page, protocmp.Transform()))
			assert.Equal(t, url.Values{"per_page": {"500"}, "start_time": {"1796119200"}}, d.queries[export])
		})
}

// The export takes no start within its latest stretch.
func TestTheLatestChangesAreAskedForFromEarlier(t *testing.T) {
	each(t, func() *desk { return &desk{answers: map[string]string{export: `{"users":[],"end_of_stream":true}`}} },
		func(t *testing.T, executor integrations.Executor, d *desk) {
			now := time.Now()
			page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: now.Format(time.RFC3339), UpdatedUntil: now.Add(time.Hour).Format(time.RFC3339)})
			assert.Nil(t, page.GetIssue())
			start, err := strconv.ParseInt(d.queries[export].Get("start_time"), 10, 64)
			require.NoError(t, err)
			assert.InDelta(t, now.Add(-90*time.Second).Unix(), start, 30)
		})
}

func TestAPeriodThatCannotBeReadIsUnsupported(t *testing.T) {
	for name, window := range map[string]*v1.ImportReadWindow{
		"no end":   {UpdatedFrom: "2026-12-01T10:00:00Z"},
		"no start": {UpdatedUntil: "2026-12-01T10:00:00Z"},
		"no time":  {UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T10:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, d *desk) {
				want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
				assert.Empty(t, cmp.Diff(want, read(t, executor, "", window), protocmp.Transform()))
				assert.Empty(t, d.sent)
			})
		})
	}
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	both := []string{token, export}
	for name, test := range map[string]struct {
		status map[string]int
		want   v1.IssueKind
		sent   []string
	}{
		"a refused client": {map[string]int{token: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{token}},
		"a refused token":  {map[string]int{export: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, both},
		"not allowed":      {map[string]int{export: 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, both},
		"throttled":        {map[string]int{export: 429}, v1.IssueKind_ISSUE_KIND_THROTTLED, both},
		"down":             {map[string]int{export: 500}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, both},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{status: test.status} },
				func(t *testing.T, executor integrations.Executor, d *desk) {
					want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: test.want}}
					assert.Empty(t, cmp.Diff(want, read(t, executor, "", nil), protocmp.Transform()))
					assert.Equal(t, test.sent, d.sent)
				})
		})
	}
}

func TestAListThatCannotBeTrustedFailsThePage(t *testing.T) {
	for name, body := range map[string]string{
		"no next page":         `{"users":[],"after_cursor":null,"end_of_stream":false}`,
		"the same page again":  `{"users":[],"after_cursor":"this-page","end_of_stream":false}`,
		"a user without an id": `{"users":[{"email":"ada@example.com","role":"end-user","active":true}],"end_of_stream":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: map[string]string{export: body}} },
				func(t *testing.T, executor integrations.Executor, d *desk) {
					_, err := executor.ReadImportPage(t.Context(), importRequest("this-page", nil))
					// The executor keeps the adapter's own error to itself.
					require.ErrorContains(t, err, "failed")
					assert.Equal(t, []string{token, export}, d.sent)
				})
		})
	}
}

// delivery is a callback signed with a key at a time.
func delivery(key string, at time.Time, body string) *v1.VerifyCallbackRequest {
	timestamp := at.UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, timestamp+body)
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "X-Zendesk-Webhook-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "X-Zendesk-Webhook-Signature-Timestamp", Values: [][]byte{[]byte(timestamp)}},
		},
	}
}

func deliver(t *testing.T, executor integrations.Executor, key string, at time.Time, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), delivery(key, at, body))
	require.NoError(t, err)
	return reply
}

const eventID = "cbe4028c-7239-495d-b020-f22348516046"

// ticket is Zendesk's documented sample of a ticket event.
func ticket(kind string, event any) string {
	return jsontest.Of(object{
		"account_id": 22129848, "detail": object{
			"actor_id": "8447388090494", "assignee_id": "8447388090494", "brand_id": "8447346621310",
			"created_at": "2025-01-08T10:12:07Z", "description": "private description", "id": "5158", "is_public": true, "priority": "LOW",
			"requester_id": "8447388090494", "status": "OPEN", "subject": "private subject", "tags": list{"ticket-info-test-tag"}, "type": "TASK",
			"updated_at": "2025-01-08T10:12:07Z", "via": object{"channel": "web_service"},
		},
		"event": event, "id": eventID, "subject": "zen:ticket:5158", "time": "2025-01-08T10:12:07.672717030Z",
		"type": "zen:event-type:ticket." + kind, "zendesk_event_version": "2022-11-06",
	})
}

func status(previous, current string) string {
	return ticket("status_changed", object{"previous": previous, "current": current})
}

func TestWhichEventsAreReported(t *testing.T) {
	verified, unsupported := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	unauthentic, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	now := time.Now()
	created := ticket("created", object{"meta": object{}})
	for name, test := range map[string]struct {
		key     string
		at      time.Time
		body    string
		outcome v1.CallbackOutcome
		kind    string
	}{
		"created":          {secret, now, created, verified, "opened"},
		"solved":           {secret, now, status("OPEN", "SOLVED"), verified, "closed"},
		"closed outright":  {secret, now, status("OPEN", "CLOSED"), verified, "closed"},
		"closed by itself": {secret, now, status("SOLVED", "CLOSED"), unsupported, ""},
		"reopened":         {secret, now, status("SOLVED", "OPEN"), unsupported, ""},
		"answered":         {secret, now, status("OPEN", "PENDING"), unsupported, ""},
		"closed by merge":  {secret, now, jsontest.Edit(t, status("OPEN", "CLOSED"), jsontest.Replace("/detail/tags/0", "closed_by_merge")), unsupported, ""},
		"tags":             {secret, now, ticket("tags_changed", object{"current": list{"a"}, "previous": list{}}), unsupported, ""},
		"of nobody":        {secret, now, jsontest.Edit(t, created, jsontest.Remove("/detail/requester_id")), unsupported, ""},
		"forged":           {"guess", now, created, unauthentic, ""},
		"stale":            {secret, now.Add(-6 * time.Minute), created, unauthentic, ""},
		"from the future":  {secret, now.Add(6 * time.Minute), created, unauthentic, ""},
		"not JSON":         {secret, now, `ticket`, malformed, ""},
		"no type":          {secret, now, jsontest.Edit(t, created, jsontest.Remove("/type")), malformed, ""},
		"no id":            {secret, now, jsontest.Edit(t, created, jsontest.Remove("/id")), malformed, ""},
		"no time":          {secret, now, jsontest.Edit(t, created, jsontest.Remove("/time")), malformed, ""},
		"no ticket":        {secret, now, jsontest.Edit(t, created, jsontest.Remove("/detail/id")), malformed, ""},
		"a path as an id":  {secret, now, jsontest.Edit(t, created, jsontest.Replace("/detail/requester_id", "1/../me")), malformed, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, d *desk) {
				reply := deliver(t, executor, test.key, test.at, test.body)
				assert.Empty(t, d.sent)
				if test.kind == "" {
					assert.Empty(t, cmp.Diff(&v1.VerifyCallbackResponse{Outcome: test.outcome}, reply, protocmp.Transform()))
					return
				}
				want := &v1.VerifyCallbackResponse{
					Outcome: test.outcome, Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
					Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
						NotificationReferences: []*v1.NotificationReference{{Kind: test.kind, Id: "5158", DeliveryId: eventID}},
					}},
				}
				assert.Empty(t, cmp.Diff(want, reply, protocmp.Transform(), protocmp.IgnoreFields(&v1.NotificationReference{}, "facts")))
				references := reply.GetBusinessEvents().GetNotificationReferences()
				require.Len(t, references, 1)
				var facts object
				require.NoError(t, json.Unmarshal(references[0].GetFacts(), &facts))
				assert.NotContains(t, fmt.Sprint(facts), "private")
			})
		})
	}
}

func TestADeliveryThatIsNotPostedIsMalformed(t *testing.T) {
	each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, _ *desk) {
		req := delivery(secret, time.Now(), ticket("created", object{}))
		req.Method = http.MethodGet
		response, err := executor.VerifyCallback(t.Context(), req)
		require.NoError(t, err)
		want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	references := deliver(t, executor, secret, time.Now(), body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, Reference: references[0],
	})
	require.NoError(t, err)
	return reply
}

func user(role string, active, suspended bool, email string) string {
	return jsontest.Of(object{"user": object{
		"id": 8447388090494, "name": "Ada Lovelace", "role": role, "active": active, "suspended": suspended, "email": email,
	}})
}

func TestATicketEventIsAboutItsRequester(t *testing.T) {
	for name, test := range map[string]struct{ body, action string }{
		"opened": {ticket("created", object{}), "Ticket Opened"},
		"closed": {status("PENDING", "SOLVED"), "Ticket Closed"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk {
				return &desk{answers: map[string]string{requester: user("end-user", true, false, "ada@example.com")}}
			}, func(t *testing.T, executor integrations.Executor, d *desk) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				require.Len(t, items, 2)
				for _, item := range items {
					assert.Empty(t, item.GetUserId())
					assert.Equal(t, eventID, item.GetMessageId())
					assert.Equal(t, "2025-01-08T10:12:07.67271703Z", item.GetOccurredAt().AsTime().Format(time.RFC3339Nano))
				}
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada","lastName":"Lovelace"}`)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"channel":"web_service","ticketId":"5158"}`)
				assert.Equal(t, []string{token, requester}, d.sent)
			})
		})
	}
}

func TestATicketWithoutSomeOfItsDetails(t *testing.T) {
	each(t, func() *desk {
		nameless := jsontest.Edit(t, user("end-user", true, false, "ada@example.com"), jsontest.Remove("/user/name"))
		return &desk{answers: map[string]string{requester: nameless}}
	}, func(t *testing.T, executor integrations.Executor, _ *desk) {
		body := jsontest.Edit(t, ticket("created", object{}), jsontest.Remove("/detail/via"))
		items := resolve(t, executor, body).GetOperations().GetItems()
		require.Len(t, items, 2)
		jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com"}`)
		jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"ticketId":"5158"}`)
	})
}

func TestATicketThatIsNotRecorded(t *testing.T) {
	skipped := func(reason string) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
			Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
		}}}
	}
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	issue := func(kind v1.IssueKind) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind}}
	}
	notFound := ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)
	both := []string{token, requester}
	for name, test := range map[string]struct {
		user   string
		status map[string]int
		want   *v1.ResolveNotificationResponse
		sent   []string
	}{
		"an agent":         {user("agent", true, false, "a@example.com"), nil, skipped("the ticket's requester is not an end user"), both},
		"a suspended user": {user("end-user", true, true, "a@example.com"), nil, skipped("the ticket's requester is suspended"), both},
		"no email":         {user("end-user", true, false, ""), nil, skipped("the ticket's requester has no email address"), both},
		"a deleted user":   {user("end-user", false, false, "a@example.com"), nil, notFound, both},
		"no user in it":    {`{}`, nil, issue(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), both},
		"gone":             {"", map[string]int{requester: 404}, notFound, both},
		"out of sight":     {"", map[string]int{requester: 403}, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), both},
		"throttled":        {"", map[string]int{requester: 429}, issue(v1.IssueKind_ISSUE_KIND_THROTTLED), both},
		"a refused client": {"", map[string]int{token: 401}, issue(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), []string{token}},
		"while down":       {"", map[string]int{requester: 502}, issue(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), both},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: map[string]string{requester: test.user}, status: test.status} },
				func(t *testing.T, executor integrations.Executor, d *desk) {
					assert.Empty(t, cmp.Diff(test.want, resolve(t, executor, status("PENDING", "SOLVED")), protocmp.Transform()))
					assert.Equal(t, test.sent, d.sent)
				})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(zendesk.New(&http.Client{Transport: &desk{answers: map[string]string{me: `{"user":{"id":1,"role":"admin"}}`}}})))
	integrationstest.SettingsVersions(t, registry, zendesk.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "example", report.GetAccountId())
		})
}

// The list may be left out when it is empty, so the end of the stream tells a page from another answer.
func TestAPageWithoutTheEndOfTheStreamIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.ReadImportPageResponse
	}{
		"missing": {`{}`, &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}},
		"empty":   {`{"users":[],"after_cursor":null,"end_of_stream":true}`, &v1.ReadImportPageResponse{Complete: true}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: map[string]string{export: test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *desk) {
					assert.Empty(t, cmp.Diff(test.want, read(t, executor, "", nil), protocmp.Transform()))
				})
		})
	}
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "other", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "users", SyncMode: "all"})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "tickets", Url: "https://example.com/hook", Active: true})
			return reply.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: another, Reference: deliver(t, executor, secret, time.Now(), status("OPEN", "SOLVED")).GetBusinessEvents().GetNotificationReferences()[0]})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, d *desk) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, d.sent)
			})
		})
	}
}
