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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/zendesk"
)

const secret = "example-signing-secret"

const token = "POST /oauth/tokens"

// desk answers "METHOD /path" and keeps the requests it was sent.
type desk struct {
	answers map[string]string
	status  map[string]int
	sent    []string
	queries map[string]string
	bodies  []string
}

func (d *desk) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "example.zendesk.com" {
		return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
	}
	call := req.Method + " " + req.URL.Path
	if call != token && req.Header.Get("Authorization") != "Bearer example-token" {
		return nil, fmt.Errorf("unexpected token")
	}
	d.sent = append(d.sent, call)
	if d.queries == nil {
		d.queries = map[string]string{}
	}
	d.queries[call] = req.URL.RawQuery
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
	if err := registry.Register(zendesk.New(client)); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	return report
}

const me = "GET /api/v2/users/me"

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		answer string
		status map[string]int
		token  string
		issue  v1.IssueKind
	}{
		"an administrator": {answer: `{"user":{"id":1,"role":"admin"}}`},
		"an agent":         {answer: `{"user":{"id":1,"role":"agent"}}`, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"nobody":           {answer: `{"user":{"id":null,"role":"end-user"}}`, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a wrong secret":   {status: map[string]int{token: 401}, token: `{"error":"invalid_client"}`, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a wrong grant":    {status: map[string]int{token: 400}, token: `{"error":"invalid_grant"}`, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a narrow client":  {status: map[string]int{token: 400}, token: `{"error":"invalid_scope"}`, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no such account":  {status: map[string]int{token: 404}, token: `<html></html>`, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a narrow token":   {status: map[string]int{me: 403}, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":        {status: map[string]int{me: 429}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"down":             {status: map[string]int{token: 503}, token: `{}`, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk {
				answers := map[string]string{me: test.answer}
				if test.token != "" {
					answers[token] = test.token
				}
				return &desk{answers: answers, status: test.status}
			}, func(t *testing.T, executor integrations.Executor, d *desk) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.issue || (test.issue == 0) != (report.GetAccountId() == "example") {
					t.Errorf("report = %v", report)
				}
				if !strings.Contains(d.bodies[0], `"grant_type":"client_credentials"`) || !strings.Contains(d.bodies[0], `"scope":"users:read"`) {
					t.Errorf("token request = %s", d.bodies[0])
				}
			})
		})
	}
}

// A subdomain that could name another host is never sent the secret.
func TestOnlyALabelUnderZendeskIsCalled(t *testing.T) {
	for _, subdomain := range []string{"", "evil.example.com", "evil.example.com/", "a@b", "a#", "-a", "a-", "Example", strings.Repeat("a", 64)} {
		each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, d *desk) {
			report := check(t, executor, map[string]string{"subdomain": subdomain, "clientId": "id", "clientSecret": "secret"})
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(d.sent) != 0 {
				t.Errorf("%q: %v after %v", subdomain, report, d.sent)
			}
		})
	}
}

const export = "GET /api/v2/incremental/users/cursor"

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, StreamId: "users", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestEndUsersAreRead(t *testing.T) {
	users := `{"users":[
		{"id":7,"name":"Ada King Lovelace","email":"ada@example.com","phone":"+44 20 7946 0958","locale":"en-GB","role":"end-user","active":true,"updated_at":"2026-12-01T10:00:00Z","notes":"private"},
		{"id":8,"name":"Agent","email":"agent@example.com","role":"agent","active":true},
		{"id":9,"name":"Admin","email":"admin@example.com","role":"admin","active":true},
		{"id":10,"name":"Deleted","email":"gone@example.com","role":"end-user","active":false},
		{"id":11,"name":"Spam","email":"spam@example.com","role":"end-user","active":true,"suspended":true},
		{"id":12,"name":"Nobody","role":"end-user","active":true}],
		"after_cursor":"next-page","end_of_stream":false}`
	each(t, func() *desk { return &desk{answers: map[string]string{export: users}} },
		func(t *testing.T, executor integrations.Executor, d *desk) {
			page := read(t, executor, "", nil)
			if page.GetComplete() || string(page.GetCheckpoint()) != "next-page" || len(page.GetOperations()) != 2 || d.queries[export] != "per_page=500&start_time=0" {
				t.Fatalf("page = %v after %q", page, d.queries[export])
			}
			// An end user with no way to reach them is named; staff, deleted and suspended users are not.
			if skipped := page.GetOperations()[1].GetSkipped(); skipped.GetExternalId() != "12" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
				t.Errorf("skipped = %v", skipped)
			}
			person := page.GetOperations()[0].GetCustomer()
			if person.GetExternalId() != "7" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" || person.GetFirstName() != "Ada" ||
				person.GetLastName() != "King Lovelace" || person.GetLocale() != "en-GB" || person.GetEmailSubscription() != nil || len(person.GetProperties()) != 0 {
				t.Errorf("person = %v", person)
			}
			read(t, executor, "next-page-2", nil)
			if d.queries[export] != "cursor=next-page-2&per_page=500" {
				t.Errorf("query = %s", d.queries[export])
			}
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
			if !page.GetComplete() || len(page.GetCheckpoint()) != 0 || len(page.GetOperations()) != 1 || page.GetOperations()[0].GetCustomer().GetExternalId() != "7" {
				t.Errorf("page = %v", page)
			}
			if d.queries[export] != "per_page=500&start_time=1796119200" {
				t.Errorf("query = %s", d.queries[export])
			}
			if issue := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z"}).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Errorf("issue = %v", issue)
			}
		})
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	for status, want := range map[int]v1.IssueKind{
		401: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		429: v1.IssueKind_ISSUE_KIND_THROTTLED, 500: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *desk { return &desk{status: map[string]int{export: status}} },
			func(t *testing.T, executor integrations.Executor, _ *desk) {
				if page := read(t, executor, "", nil); page.GetIssue().GetKind() != want || page.GetComplete() {
					t.Errorf("%d: page = %v", status, page)
				}
			})
	}
}

func deliver(t *testing.T, executor integrations.Executor, key string, at time.Time, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	timestamp := at.UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, timestamp+body)
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook", Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "X-Zendesk-Webhook-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "X-Zendesk-Webhook-Signature-Timestamp", Values: [][]byte{[]byte(timestamp)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// ticket is Zendesk's documented sample of a ticket event.
func ticket(kind, event string) string {
	return fmt.Sprintf(`{"account_id":22129848,"detail":{"actor_id":"8447388090494","assignee_id":"8447388090494","brand_id":"8447346621310",
		"created_at":"2025-01-08T10:12:07Z","description":"private description","id":"5158","is_public":true,"priority":"LOW",
		"requester_id":"8447388090494","status":"OPEN","subject":"private subject","tags":["ticket-info-test-tag"],"type":"TASK",
		"updated_at":"2025-01-08T10:12:07Z","via":{"channel":"web_service"}},"event":%s,
		"id":"cbe4028c-7239-495d-b020-f22348516046","subject":"zen:ticket:5158","time":"2025-01-08T10:12:07.672717030Z",
		"type":"zen:event-type:ticket.%s","zendesk_event_version":"2022-11-06"}`, event, kind)
}

func status(previous, current string) string {
	return ticket("status_changed", fmt.Sprintf(`{"previous":%q,"current":%q}`, previous, current))
}

func TestWhichEventsAreReported(t *testing.T) {
	verified, unsupported := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	unauthentic, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	now := time.Now()
	for name, test := range map[string]struct {
		key     string
		at      time.Time
		body    string
		outcome v1.CallbackOutcome
		kind    string
	}{
		"created":          {secret, now, ticket("created", `{"meta":{}}`), verified, "opened"},
		"solved":           {secret, now, status("OPEN", "SOLVED"), verified, "closed"},
		"closed outright":  {secret, now, status("OPEN", "CLOSED"), verified, "closed"},
		"closed by itself": {secret, now, status("SOLVED", "CLOSED"), unsupported, ""},
		"reopened":         {secret, now, status("SOLVED", "OPEN"), unsupported, ""},
		"closed by merge":  {secret, now, strings.Replace(status("OPEN", "CLOSED"), `"ticket-info-test-tag"`, `"closed_by_merge"`, 1), unsupported, ""},
		"tags":             {secret, now, ticket("tags_changed", `{"current":["a"],"previous":[]}`), unsupported, ""},
		"forged":           {"guess", now, ticket("created", `{}`), unauthentic, ""},
		"stale":            {secret, now.Add(-6 * time.Minute), ticket("created", `{}`), unauthentic, ""},
		"from the future":  {secret, now.Add(6 * time.Minute), ticket("created", `{}`), unauthentic, ""},
		"not JSON":         {secret, now, `ticket`, malformed, ""},
		"a path as an id":  {secret, now, strings.Replace(ticket("created", `{}`), `"requester_id":"8447388090494"`, `"requester_id":"1/../me"`, 1), malformed, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{} }, func(t *testing.T, executor integrations.Executor, _ *desk) {
				reply := deliver(t, executor, test.key, test.at, test.body)
				references := reply.GetBusinessEvents().GetNotificationReferences()
				if reply.GetOutcome() != test.outcome || (test.kind != "") != (len(references) == 1) {
					t.Fatalf("reply = %v", reply)
				}
				if test.kind == "" {
					return
				}
				reference := references[0]
				if reference.GetKind() != test.kind || reference.GetDeliveryId() != "cbe4028c-7239-495d-b020-f22348516046" || reference.GetId() != "5158" ||
					strings.Contains(string(reference.GetFacts()), "private") || reference.GetPerson() != nil {
					t.Errorf("reference = %v", reference)
				}
			})
		})
	}
}

func TestATicketEventIsAboutItsRequester(t *testing.T) {
	const requester = "GET /api/v2/users/8447388090494"
	items := func(t *testing.T, reply *v1.ResolveNotificationResponse) []*v1.EventSourceResult {
		t.Helper()
		if len(reply.GetOperations().GetItems()) == 0 {
			t.Fatalf("reply = %v", reply)
		}
		return reply.GetOperations().GetItems()
	}
	skipped := func(t *testing.T, reply *v1.ResolveNotificationResponse) {
		if items(t, reply)[0].GetIgnore() == nil {
			t.Errorf("reply = %v", reply)
		}
	}
	notFound := func(t *testing.T, reply *v1.ResolveNotificationResponse) {
		if reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("reply = %v", reply)
		}
	}
	issue := func(want v1.IssueKind) func(*testing.T, *v1.ResolveNotificationResponse) {
		return func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			if reply.GetIssue().GetKind() != want || reply.GetResult() != nil {
				t.Errorf("reply = %v", reply)
			}
		}
	}
	user := func(role string, active, suspended bool, email string) string {
		return fmt.Sprintf(`{"user":{"id":8447388090494,"name":"Ada Lovelace","role":%q,"active":%t,"suspended":%t,"email":%q}}`, role, active, suspended, email)
	}
	for name, test := range map[string]struct {
		user   string
		status map[string]int
		check  func(t *testing.T, reply *v1.ResolveNotificationResponse)
	}{
		"an end user": {user: user("end-user", true, false, "ada@example.com"), check: func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			got := items(t, reply)
			if len(got) != 2 {
				t.Fatalf("items = %v", got)
			}
			var traits, properties map[string]any
			_ = json.Unmarshal(got[0].GetIdentify().GetTraitsJson(), &traits)
			_ = json.Unmarshal(got[1].GetTrack().GetPropertiesJson(), &properties)
			if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada lastName:Lovelace]" || got[0].GetUserId() != "" ||
				got[1].GetTrack().GetAction() != "Ticket Closed" || fmt.Sprint(properties) != "map[channel:web_service ticketId:5158]" ||
				got[1].GetMessageId() != "cbe4028c-7239-495d-b020-f22348516046" ||
				got[1].GetOccurredAt().AsTime().Format(time.RFC3339Nano) != "2025-01-08T10:12:07.67271703Z" {
				t.Errorf("items = %v", got)
			}
		}},
		"an agent":         {user: user("agent", true, false, "a@example.com"), check: skipped},
		"a suspended user": {user: user("end-user", true, true, "a@example.com"), check: skipped},
		"no email":         {user: user("end-user", true, false, ""), check: skipped},
		"a deleted user":   {user: user("end-user", false, false, "a@example.com"), check: notFound},
		"gone":             {status: map[string]int{requester: 404}, check: notFound},
		"throttled":        {status: map[string]int{requester: 429}, check: issue(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"a refused client": {status: map[string]int{token: 401}, check: issue(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"while down":       {status: map[string]int{requester: 502}, check: issue(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: map[string]string{requester: test.user}, status: test.status} },
				func(t *testing.T, executor integrations.Executor, d *desk) {
					reference := deliver(t, executor, secret, time.Now(), status("PENDING", "SOLVED")).GetBusinessEvents().GetNotificationReferences()[0]
					reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
						Account: &v1.Account{ProviderId: zendesk.ID, SettingsVersion: zendesk.SettingsVersion, Id: "example", Access: integrations.ByCredentials(credentials)}, Reference: reference,
					})
					if err != nil || !slices.Contains(d.sent, token) {
						t.Fatal(err, d.sent)
					}
					test.check(t, reply)
				})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(zendesk.New(&http.Client{Transport: &desk{answers: map[string]string{me: `{"user":{"id":1,"role":"admin"}}`}}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, zendesk.ID,
		func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
			if report := check(t, executor, example.Account); report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v", report)
			}
		})
}

// The list may be left out when it is empty, so the end of the stream tells a page from another answer.
func TestAPageWithoutTheEndOfTheStreamIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"users":[],"after_cursor":null,"end_of_stream":true}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *desk { return &desk{answers: map[string]string{export: test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *desk) {
					page := read(t, executor, "", nil)
					if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
						t.Errorf("page = %v", page)
					}
				})
		})
	}
}
