package calendly_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/calendly"
)

const (
	key      = "an-example-signing-key"
	address  = "https://app.example.com/hooks/example"
	token    = "example-token"
	userURI  = "https://api.calendly.com/users/USER1"
	orgURI   = "https://api.calendly.com/organizations/ORG1"
	me       = `{"resource":{"uri":"` + userURI + `","current_organization":"` + orgURI + `"}}`
	admin    = `{"collection":[{"role":"admin","organization":"` + orgURI + `"}]}`
	member   = `{"collection":[{"role":"user","organization":"` + orgURI + `"}]}`
	empty    = `{"collection":[],"pagination":{"count":0,"next_page":null}}`
	listHook = "GET /webhook_subscriptions"
)

var credentials = map[string]string{"accessToken": token}

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex   sync.Mutex
	replies map[string][]reply
	sent    []string
	queries map[string][]string
	bodies  map[string]string
}

func newService(role string) *service {
	return &service{replies: map[string][]reply{
		"GET /users/me":                 {{200, me}},
		"GET /organization_memberships": {{200, role}},
		listHook:                        {{200, empty}},
		"GET /scheduled_events":         {{200, empty}},
		"POST /webhook_subscriptions":   {{201, `{}`}},
	}}
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.calendly.com" || req.Header.Get("Authorization") != "Bearer "+token {
		return nil, fmt.Errorf("unexpected host or token")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + req.URL.Path
	s.sent = append(s.sent, call)
	if s.queries == nil {
		s.queries, s.bodies = map[string][]string{}, map[string]string{}
	}
	s.queries[call] = append(s.queries[call], req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = string(body)
	}
	got := reply{404, `{"title":"Resource Not Found"}`}
	if replies := s.replies[call]; len(replies) != 0 {
		got = replies[0]
		if len(replies) > 1 {
			s.replies[call] = replies[1:]
		}
	}
	header := http.Header{}
	if got.status >= 300 && got.status < 400 {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: got.status, Header: header, Body: io.NopCloser(strings.NewReader(got.body)), Request: req}, nil
}

func (s *service) executors(t *testing.T) map[string]integrations.Executor {
	t.Helper()
	registry := integrations.NewRegistry()
	if err := registry.Register(calendly.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func delivery(t *testing.T, name, signedWith string, at time.Time) *v1.VerifyCallbackRequest {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	stamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(signedWith))
	_, _ = mac.Write([]byte(stamp + "."))
	_, _ = mac.Write(body)
	return &v1.VerifyCallbackRequest{
		ProviderId: calendly.ID, SettingsVersion: 1, Method: http.MethodPost, Url: address, Body: body,
		Settings: map[string]string{"signingKey": key},
		Headers: []*v1.CallbackHeader{{Name: "Calendly-Webhook-Signature", Values: [][]byte{
			[]byte("t=" + stamp + ",v1=" + hex.EncodeToString(mac.Sum(nil))),
		}}},
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestDeliveries(t *testing.T) {
	const times = `"endTime":"2026-12-28T15:30:00Z","eventTypeId":"TYPE1","eventTypeName":"Intro call","startTime":"2026-12-28T15:00:00Z"}`
	for name, want := range map[string]struct{ action, id, at, properties string }{
		"booked":      {"Meeting Booked", "calendly-INV1-booked", "2026-12-20T10:00:00Z", "{" + times},
		"rescheduled": {"Meeting Rescheduled", "calendly-INV2-rescheduled", "2026-12-20T10:00:00Z", "{" + times},
		"canceled":    {"Meeting Canceled", "calendly-INV1-canceled", "2026-12-21T09:00:00Z", `{"canceledBy":"invitee",` + times},
		"no_show":     {"Meeting No-Show", "calendly-INV1-noshow-NS1", "2026-12-28T16:00:00Z", "{" + times},
	} {
		for kind, executor := range newService(admin).executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				response := verify(t, executor, delivery(t, name, key, time.Now()))
				events := response.GetBusinessEvents()
				operations := events.GetOperations()
				if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(operations) != 2 || events.GetDeliveryId() != want.id {
					t.Fatalf("response %v", response)
				}
				if traits := string(operations[0].GetIdentify().GetTraitsJson()); traits != `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}` {
					t.Errorf("traits %s", traits)
				}
				track := operations[1]
				if track.GetTrack().GetAction() != want.action || track.GetMessageId() != want.id || track.GetUserId() != "" ||
					track.GetOccurredAt().AsTime().Format(time.RFC3339) != want.at || string(track.GetTrack().GetPropertiesJson()) != want.properties {
					t.Errorf("track %v %s", track, track.GetTrack().GetPropertiesJson())
				}
				// A retry signed later gives the same ids.
				again := verify(t, executor, delivery(t, name, key, time.Now().Add(-time.Minute)))
				if again.GetBusinessEvents().GetDeliveryId() != want.id {
					t.Errorf("retry %v", again)
				}
			})
		}
	}
}

func TestRefusedAndIgnoredDeliveries(t *testing.T) {
	for kind, executor := range newService(admin).executors(t) {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			for name, req := range map[string]*v1.VerifyCallbackRequest{
				"forged": delivery(t, "booked", "another-signing-key", now),
				"stale":  delivery(t, "booked", key, now.Add(-time.Hour)),
				"future": delivery(t, "booked", key, now.Add(time.Hour)),
				"no key": func() *v1.VerifyCallbackRequest {
					req := delivery(t, "booked", key, now)
					req.Settings = nil
					return req
				}(),
			} {
				if got := verify(t, executor, req).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
					t.Errorf("%s: %v", name, got)
				}
			}
			moved := verify(t, executor, delivery(t, "canceled_for_reschedule", key, now)).GetBusinessEvents()
			if len(moved.GetOperations()) != 1 || moved.GetOperations()[0].GetIgnore().GetReason() == "" {
				t.Errorf("rescheduled cancellation: %v", moved)
			}
			resign := func(body string) *v1.VerifyCallbackRequest {
				req := delivery(t, "booked", key, now)
				req.Body = []byte(body)
				stamp := strconv.FormatInt(now.Unix(), 10)
				mac := hmac.New(sha256.New, []byte(key))
				_, _ = mac.Write([]byte(stamp + "." + body))
				req.Headers[0].Values = [][]byte{[]byte("t=" + stamp + ",v1=" + hex.EncodeToString(mac.Sum(nil)))}
				return req
			}
			if got := verify(t, executor, resign(`{"event":"invitee_no_show.deleted","payload":{}}`)).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
				t.Errorf("unhandled event: %v", got)
			}
			if got := verify(t, executor, resign(`not JSON`)).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
				t.Errorf("not JSON: %v", got)
			}
			body := string(delivery(t, "booked", key, now).Body)
			anonymous := verify(t, executor, resign(strings.Replace(body, "jordan@example.com", "", 1))).GetBusinessEvents()
			if len(anonymous.GetOperations()) != 1 || anonymous.GetOperations()[0].GetIgnore() == nil {
				t.Errorf("no email: %v", anonymous)
			}
		})
	}
}

func check(t *testing.T, executor integrations.Executor, held map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{ProviderId: calendly.ID, SettingsVersion: 1, Credentials: held})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCheckConnection(t *testing.T) {
	for role, account := range map[string]string{admin: "ORG1", member: "USER1"} {
		s := newService(role)
		for kind, executor := range s.executors(t) {
			got := check(t, executor, credentials)
			if got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || got.GetAccountId() != account ||
				got.GetSubscriptionTopics()[0].GetIssue().GetKind() != 0 || got.GetImportStreams()[0].GetIssue().GetKind() != 0 {
				t.Errorf("%s %s: %v", kind, account, got)
			}
		}
		if query := s.queries["GET /scheduled_events"][0]; strings.HasPrefix(query, "count=1&organization=") != (account == "ORG1") {
			t.Errorf("query %s", query)
		}
	}
}

func TestRefusals(t *testing.T) {
	for name, want := range map[string]struct {
		answer reply
		issue  v1.IssueKind
		access v1.CheckState
	}{
		"unauthorized": {reply{401, `{"message":"The access token is invalid"}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"scope":        {reply{403, `{"title":"Insufficient scope"}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"plan":         {reply{403, `{"message":"Please upgrade to a paid Calendly account."}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"not found":    {reply{404, `{}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN},
		"throttled":    {reply{429, `{}`}, v1.IssueKind_ISSUE_KIND_THROTTLED, v1.CheckState_CHECK_STATE_UNKNOWN},
		"server error": {reply{503, `<html>`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN},
		"redirect":     {reply{302, ``}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN},
	} {
		s := newService(admin)
		s.replies["GET /users/me"] = []reply{want.answer}
		for kind, executor := range s.executors(t) {
			got := check(t, executor, credentials)
			if got.GetIssue().GetKind() != want.issue || got.GetAccess() != want.access {
				t.Errorf("%s %s: %v", kind, name, got)
			}
			page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), importRequest(nil, ""))
			if err != nil || page.GetIssue().GetKind() != want.issue {
				t.Errorf("%s %s import: %v %v", kind, name, page, err)
			}
		}
		if slices.ContainsFunc(s.sent, func(call string) bool { return call != "GET /users/me" }) {
			t.Errorf("%s: sent %v", name, s.sent)
		}
	}
	s := newService(admin)
	s.replies["GET /users/me"] = []reply{{200, `jordan@example.com is not JSON`}}
	for kind, executor := range s.executors(t) {
		_, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{ProviderId: calendly.ID, SettingsVersion: 1, Credentials: credentials})
		if err == nil || strings.Contains(err.Error(), "example") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func subscribe(t *testing.T, executor integrations.Executor, account string, active bool, held map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: calendly.ID, SettingsVersion: 1, AccountId: account, TopicId: "meetings", Url: address, Active: active,
		Credentials: credentials, VerificationSettings: held,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func hooks(list ...string) string {
	return `{"collection":[` + strings.Join(list, ",") + `],"pagination":{"next_page":null}}`
}

func hook(id, url, state string) string {
	return fmt.Sprintf(`{"uri":"https://api.calendly.com/webhook_subscriptions/%s","callback_url":%q,"state":%q,"events":["invitee.created","invitee.canceled","invitee_no_show.created"]}`, id, url, state)
}

func TestSubscription(t *testing.T) {
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			run := func(role, listed string, active bool, held map[string]string) (*service, *v1.TopicSubscriptionResponse) {
				s := newService(role)
				s.replies[listHook] = []reply{{200, listed}}
				s.replies["DELETE /webhook_subscriptions/HOOK1"] = []reply{{204, ``}}
				account := "ORG1"
				if role == member {
					account = "USER1"
				}
				return s, subscribe(t, s.executors(t)[kind], account, active, held)
			}
			changes := func(s *service) []string {
				return slices.DeleteFunc(slices.Clone(s.sent), func(call string) bool { return strings.HasPrefix(call, "GET ") })
			}

			s, got := run(admin, empty, true, nil)
			made := got.GetVerificationSettings()["signingKey"]
			var body map[string]any
			if err := json.Unmarshal([]byte(s.bodies["POST /webhook_subscriptions"]), &body); err != nil {
				t.Fatal(err)
			}
			if got.GetIssue().GetKind() != 0 || len(made) < 16 || body["signing_key"] != made || body["scope"] != "organization" ||
				body["organization"] != orgURI || body["url"] != address || body["user"] != nil {
				t.Errorf("created: %v %v", got, body)
			}

			s, _ = run(member, empty, true, nil)
			if !strings.Contains(s.bodies["POST /webhook_subscriptions"], `"scope":"user"`) || !strings.Contains(s.queries[listHook][0], "user=") {
				t.Errorf("member: %v %v", s.bodies, s.queries)
			}

			held := map[string]string{"signingKey": key}
			s, got = run(admin, hooks(hook("HOOK1", address, "active")), true, held)
			if len(changes(s)) != 0 || got.GetVerificationSettings()["signingKey"] != key {
				t.Errorf("kept: %v %v", got, s.sent)
			}

			// A lost key, or a webhook Calendly disabled, replaces the webhook.
			for name, state := range map[string]struct {
				state string
				held  map[string]string
			}{"no key": {"active", nil}, "disabled": {"disabled", held}} {
				s, _ = run(admin, hooks(hook("HOOK1", address, state.state)), true, state.held)
				if want := []string{"DELETE /webhook_subscriptions/HOOK1", "POST /webhook_subscriptions"}; !slices.Equal(changes(s), want) {
					t.Errorf("%s: %v", name, changes(s))
				}
			}

			// The organization's list holds the webhook, the member's none.
			s = newService(admin)
			s.replies[listHook] = []reply{{200, hooks(hook("HOOK1", address, "active"), hook("HOOK2", "https://other.example.com/", "active"))}, {200, empty}}
			s.replies["DELETE /webhook_subscriptions/HOOK1"] = []reply{{204, ``}}
			got = subscribe(t, s.executors(t)[kind], "ORG1", false, held)
			if want := []string{"DELETE /webhook_subscriptions/HOOK1"}; !slices.Equal(changes(s), want) || got.GetIssue().GetKind() != 0 {
				t.Errorf("removed: %v %v", got, changes(s))
			}
		})
	}
}

func TestSubscriptionRefusals(t *testing.T) {
	for name, want := range map[string]struct {
		answer reply
		issue  v1.IssueKind
	}{
		"not an admin": {reply{403, `{"message":"You do not have permission"}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"plan":         {reply{403, `{"message":"Please upgrade to a paid Calendly account."}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"address":      {reply{400, `{}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"taken":        {reply{409, `{"title":"Already Exists"}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":    {reply{429, `{}`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		s := newService(admin)
		s.replies["POST /webhook_subscriptions"] = []reply{want.answer}
		for kind, executor := range s.executors(t) {
			got := subscribe(t, executor, "ORG1", true, nil)
			// The key comes beside the issue too.
			if got.GetIssue().GetKind() != want.issue || got.GetVerificationSettings()["signingKey"] == "" {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
	}
}

func importRequest(checkpoint []byte, before string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		ProviderId: calendly.ID, SettingsVersion: 1, AccountId: "ORG1", StreamId: "meetings", SyncMode: "backfill",
		Credentials: credentials, Checkpoint: checkpoint, Window: &v1.ImportReadWindow{OccurredBefore: before},
	}
}

func person(id, extra string) string {
	return `{"uri":"https://api.calendly.com/scheduled_events/EVENT1/invitees/` + id + `","email":"jordan@example.com","name":"Jordan","created_at":"2026-12-20T10:00:00Z"` + extra + `}`
}

func TestImport(t *testing.T) {
	const event = `{"uri":"https://api.calendly.com/scheduled_events/EVENT%d","name":"Intro call","event_type":"https://api.calendly.com/event_types/TYPE1","start_time":"2026-12-28T15:00:00Z","end_time":"2026-12-28T15:30:00Z"}`
	cancellation := `,"cancellation":{"canceler_type":"host","reason":"private","created_at":"2026-12-21T09:00:00Z"}`
	for _, kind := range []string{"embedded", "remote"} {
		s := newService(admin)
		s.replies["GET /scheduled_events"] = []reply{
			{200, `{"collection":[` + fmt.Sprintf(event, 1) + `],"pagination":{"next_page":"https://api.calendly.com/scheduled_events?page_token=NEXT"}}`},
			{200, `{"collection":[` + fmt.Sprintf(event, 2) + `],"pagination":{"next_page":null}}`},
		}
		s.replies["GET /scheduled_events/EVENT1/invitees"] = []reply{{200, `{"collection":[` + strings.Join([]string{
			person("A", ""),
			person("B", `,"rescheduled":true`+cancellation),
			person("C", cancellation),
			person("D", `,"old_invitee":"https://api.calendly.com/scheduled_events/EVENT0/invitees/B","no_show":{"uri":"https://api.calendly.com/invitee_no_shows/NS1","created_at":"2026-12-28T16:00:00Z"}`),
			`{"uri":"https://api.calendly.com/scheduled_events/EVENT1/invitees/E","created_at":"2026-12-20T10:00:00Z"}`,
		}, ",") + `],"pagination":{"next_page":null}}`}}
		s.replies["GET /scheduled_events/EVENT2/invitees"] = []reply{{200, `{"collection":[` + person("F", "") + `],"pagination":{"next_page":null}}`}}
		reader := s.executors(t)[kind].(integrations.ImportStreamReader)
		var ids []string
		var checkpoint []byte
		for pages := 0; ; pages++ {
			page, err := reader.ReadImportPage(t.Context(), importRequest(checkpoint, "2026-12-27T00:00:00Z"))
			if err != nil || page.GetIssue().GetKind() != 0 || pages > 2 {
				t.Fatalf("%s: %v %v", kind, page, err)
			}
			for _, operation := range page.GetOperations() {
				if skipped := operation.GetSkipped(); skipped != nil {
					ids = append(ids, "skipped "+skipped.GetExternalId())
					continue
				}
				ids = append(ids, operation.GetEvent().GetMessageId())
			}
			if page.GetComplete() {
				break
			}
			checkpoint = page.GetCheckpoint()
		}
		// The no-show happened after the bound.
		want := []string{
			"calendly-A-booked", "calendly-B-booked", "calendly-C-booked", "calendly-C-canceled", "calendly-D-rescheduled",
			"skipped E", "calendly-F-booked",
		}
		if !slices.Equal(ids, want) {
			t.Errorf("%s: %v", kind, ids)
		}
		if query := s.queries["GET /scheduled_events"][1]; !strings.Contains(query, "page_token=NEXT") {
			t.Errorf("query %s", query)
		}
	}
}

// A group meeting with more invitees than one answer holds goes on from the invitee page it stopped at.
func TestImportLargeMeeting(t *testing.T) {
	people := func(prefix, next string) reply {
		var list []string
		for i := range 100 {
			list = append(list, person(prefix+strconv.Itoa(i), `,"cancellation":{"canceler_type":"host","created_at":"2026-12-21T09:00:00Z"}`))
		}
		return reply{200, `{"collection":[` + strings.Join(list, ",") + `],"pagination":{"next_page":` + next + `}}`}
	}
	s := newService(admin)
	s.replies["GET /scheduled_events"] = []reply{{200, `{"collection":[{"uri":"https://api.calendly.com/scheduled_events/EVENT1"}],"pagination":{"next_page":null}}`}}
	s.replies["GET /scheduled_events/EVENT1/invitees"] = []reply{
		people("A", `"https://api.calendly.com/x?page_token=MORE"`), people("B", "null"),
	}
	reader := s.executors(t)["remote"].(integrations.ImportStreamReader)
	first, err := reader.ReadImportPage(t.Context(), importRequest(nil, ""))
	if err != nil || first.GetComplete() || len(first.GetOperations()) != 200 {
		t.Fatalf("first: %d %v", len(first.GetOperations()), err)
	}
	second, err := reader.ReadImportPage(t.Context(), importRequest(first.GetCheckpoint(), ""))
	if err != nil || !second.GetComplete() || len(second.GetOperations()) != 200 ||
		!strings.Contains(s.queries["GET /scheduled_events/EVENT1/invitees"][1], "page_token=MORE") {
		t.Fatalf("second: %v %v", second.GetCheckpoint(), err)
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(calendly.New(&http.Client{Transport: newService(admin)})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, calendly.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if got := check(t, executor, example.Account); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("response %v", got)
		}
	})
}

// A token of another account neither imports nor answers for the webhooks.
func TestAnotherAccount(t *testing.T) {
	for _, role := range []string{admin, member} {
		for _, kind := range []string{"embedded", "remote"} {
			s := newService(role)
			executor := s.executors(t)[kind]
			req := importRequest(nil, "")
			req.AccountId = "OTHER"
			page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), req)
			if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("%s import: %v %v", kind, page, err)
			}
			for _, active := range []bool{true, false} {
				if got := subscribe(t, executor, "OTHER", active, nil); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
					t.Errorf("%s active %v: %v", kind, active, got)
				}
			}
			if slices.ContainsFunc(s.sent, func(call string) bool {
				return call != "GET /users/me" && call != "GET /organization_memberships"
			}) {
				t.Errorf("%s: sent %v", kind, s.sent)
			}
		}
	}
}

// An account keeps the scope it was bound with when the member's role changes.
func TestRoleChange(t *testing.T) {
	refusal := reply{403, `{"message":"You do not have permission"}`}
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			bound := func(s *service, account string) (*v1.CheckConnectionResponse, *v1.ReadImportPageResponse) {
				executor := s.executors(t)[kind]
				checked, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: calendly.ID, SettingsVersion: 1, AccountId: account, Credentials: credentials,
				})
				if err != nil {
					t.Fatal(err)
				}
				req := importRequest(nil, "")
				req.AccountId = account
				page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				return checked, page
			}

			// Promoted: the member's account stays the member's.
			s := newService(admin)
			checked, page := bound(s, "USER1")
			if checked.GetAccountId() != "USER1" || page.GetIssue().GetKind() != 0 {
				t.Errorf("promoted: %v %v", checked, page)
			}
			for _, query := range s.queries["GET /scheduled_events"] {
				if strings.Contains(query, "organization=") {
					t.Errorf("promoted read the organization: %s", query)
				}
			}
			s = newService(admin)
			subscribe(t, s.executors(t)[kind], "USER1", true, nil)
			if !strings.Contains(s.bodies["POST /webhook_subscriptions"], `"scope":"user"`) {
				t.Errorf("promoted: %s", s.bodies["POST /webhook_subscriptions"])
			}
			// A webhook of either scope is removed.
			for name, listed := range map[string][]reply{
				"made as a member": {{200, empty}, {200, hooks(hook("HOOK1", address, "active"))}},
				"made as an admin": {{200, hooks(hook("HOOK1", address, "active"))}, {200, empty}},
			} {
				s = newService(admin)
				s.replies[listHook] = listed
				s.replies["DELETE /webhook_subscriptions/HOOK1"] = []reply{{204, ``}}
				if got := subscribe(t, s.executors(t)[kind], "USER1", false, nil); got.GetIssue().GetKind() != 0 ||
					!slices.Contains(s.sent, "DELETE /webhook_subscriptions/HOOK1") {
					t.Errorf("%s: %v %v", name, got, s.sent)
				}
			}

			// Demoted: the organization's account is refused.
			s = newService(member)
			checked, page = bound(s, "ORG1")
			if checked.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Errorf("demoted: %v %v", checked, page)
			}
			s = newService(member)
			if got := subscribe(t, s.executors(t)[kind], "ORG1", true, nil); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED ||
				slices.Contains(s.sent, "POST /webhook_subscriptions") {
				t.Errorf("demoted: %v %v", got, s.sent)
			}
			// The organization's webhook cannot be listed, so its removal does not answer success.
			s = newService(member)
			s.replies[listHook] = []reply{refusal, {200, empty}}
			if got := subscribe(t, s.executors(t)[kind], "ORG1", false, nil); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Errorf("demoted removal: %v", got)
			}
			// A member's removal does not need the organization's.
			s = newService(member)
			s.replies[listHook] = []reply{refusal, {200, empty}}
			if got := subscribe(t, s.executors(t)[kind], "USER1", false, nil); got.GetIssue().GetKind() != 0 {
				t.Errorf("member removal: %v", got)
			}
		})
	}
}
