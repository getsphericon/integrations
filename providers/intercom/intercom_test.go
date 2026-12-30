package intercom_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/intercom"
)

const secret = "example-client-secret"

// workspace answers "METHOD /path" and keeps the requests it was sent.
type workspace struct {
	host    string
	answers map[string]string
	status  map[string]int
	sent    []string
	bodies  []string
}

func (w *workspace) RoundTrip(req *http.Request) (*http.Response, error) {
	host := w.host
	if host == "" {
		host = "api.intercom.io"
	}
	if req.URL.Host != host || req.Header.Get("Authorization") != "Bearer example-access-token" || req.Header.Get("Intercom-Version") != "2.15" {
		return nil, fmt.Errorf("unexpected host, token or version")
	}
	call := req.Method + " " + req.URL.Path
	w.sent = append(w.sent, call)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		w.bodies = append(w.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{"type":"error.list","errors":[{"code":"not_found"}]}`
	if known, ok := w.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := w.status[call]; set != 0 {
		status = set
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a workspace of its own.
func each(t *testing.T, open func() *workspace, run func(t *testing.T, executor integrations.Executor, w *workspace)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			w := open()
			registry := executor.NewRegistry()
			if err := registry.Register(intercom.New(&http.Client{Transport: w})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, w)
		})
	}
}

var credentials = map[string]string{"region": "us", "accessToken": "example-access-token"}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

const (
	me   = "GET /me"
	list = "GET /contacts"
	app  = `{"type":"admin","id":"991267459","app":{"type":"app","id_code":"a86dr8yl","region":"US"}}`
)

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		status map[string]int
		issue  v1.IssueKind
	}{
		"accepted":               {},
		"a refused token":        {map[string]int{me: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a missing scope":        {map[string]int{list: 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":              {map[string]int{me: 429}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"while Intercom is down": {map[string]int{me: 503}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *workspace {
				return &workspace{status: test.status, answers: map[string]string{me: app, list: `{"type":"list","data":[]}`}}
			}, func(t *testing.T, executor integrations.Executor, _ *workspace) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.issue || (test.issue == 0) != (report.GetAccountId() == "a86dr8yl") {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func TestEachRegionHasItsHost(t *testing.T) {
	for region, host := range map[string]string{"eu": "api.eu.intercom.io", "au": "api.au.intercom.io"} {
		each(t, func() *workspace {
			return &workspace{host: host, answers: map[string]string{me: app, list: `{"data":[]}`}}
		}, func(t *testing.T, executor integrations.Executor, _ *workspace) {
			report := check(t, executor, map[string]string{"region": region, "accessToken": "example-access-token"})
			if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("report = %v", report)
			}
		})
	}
	each(t, func() *workspace { return &workspace{} }, func(t *testing.T, executor integrations.Executor, w *workspace) {
		report := check(t, executor, map[string]string{"region": "example.com", "accessToken": "example-access-token"})
		if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(w.sent) != 0 {
			t.Errorf("report = %v after %v", report, w.sent)
		}
	})
}

const search = "POST /contacts/search"

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion, Id: "a86dr8yl", Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestContactsAreRead(t *testing.T) {
	contacts := `{"type":"list","data":[
		{"type":"contact","id":"5ba682d23d7cf92bef87bfd4","role":"user","email":"ada@example.com","phone":"+44 20 7946 0958","name":"Ada Lovelace","language_override":"en","unsubscribed_from_emails":false},
		{"type":"contact","id":"b","role":"lead","email":"bob@example.com","unsubscribed_from_emails":true},
		{"type":"contact","id":"c","role":"user","email":"cyd@example.com","marked_email_as_spam":true},
		{"type":"contact","id":"d","role":"lead","name":"Anonymous"}],
		"pages":{"type":"pages","next":{"per_page":150,"starting_after":"next-page"}}}`
	each(t, func() *workspace { return &workspace{answers: map[string]string{search: contacts}} },
		func(t *testing.T, executor integrations.Executor, w *workspace) {
			page := read(t, executor, "", nil)
			if page.GetComplete() || string(page.GetCheckpoint()) != "next-page" || len(page.GetOperations()) != 4 {
				t.Fatalf("page = %v", page)
			}
			// A lead with no way to reach them is named.
			if skipped := page.GetOperations()[3].GetSkipped(); skipped.GetExternalId() != "d" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
				t.Errorf("skipped = %v", skipped)
			}
			ada, bob, cyd := page.GetOperations()[0].GetCustomer(), page.GetOperations()[1].GetCustomer(), page.GetOperations()[2].GetCustomer()
			if ada.GetEmail() != "ada@example.com" || ada.GetPhone() != "+442079460958" || ada.GetFirstName() != "Ada" || ada.GetLastName() != "Lovelace" ||
				ada.GetLocale() != "en" || ada.GetProperties()["custom.role"].GetStringValue() != "user" || ada.GetEmailSubscription() != nil {
				t.Errorf("ada = %v", ada)
			}
			for _, refused := range []*v1.Customer{bob, cyd} {
				if refused.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED {
					t.Errorf("contact = %v", refused)
				}
			}
			if body := strings.TrimSpace(w.bodies[0]); body != `{"query":{"field":"updated_at","operator":"\u003e","value":0},"sort":{"field":"updated_at","order":"descending"},"pagination":{"per_page":150}}` {
				t.Errorf("search = %s", body)
			}
			read(t, executor, "page-2", nil)
			if !strings.Contains(w.bodies[1], `"starting_after":"page-2"`) {
				t.Errorf("search = %s", w.bodies[1])
			}
		})
}

// The search is widened by two days, so that neither reading of Intercom's date filter leaves a gap,
// and the answer is cut to the window, reaching back for what the search showed late.
func TestAWindowIsReadWithoutAGap(t *testing.T) {
	from, until := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	row := func(id string, at time.Time) string {
		return fmt.Sprintf(`{"id":%q,"role":"user","email":"%s@example.com","updated_at":%d}`, id, id, at.Unix())
	}
	rows := []string{
		row("after", until), row("last", until.Add(-time.Second)), row("late", from.Add(-9*time.Minute)), row("before", from.Add(-11*time.Minute)),
	}
	each(t, func() *workspace {
		return &workspace{answers: map[string]string{search: `{"data":[` + strings.Join(rows, ",") + `],"pages":{"type":"pages"}}`}}
	}, func(t *testing.T, executor integrations.Executor, w *workspace) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339), UpdatedUntil: until.Format(time.RFC3339)})
		var got []string
		for _, operation := range page.GetOperations() {
			got = append(got, operation.GetCustomer().GetExternalId())
		}
		if !page.GetComplete() || fmt.Sprint(got) != "[last late]" {
			t.Errorf("page = %v", page)
		}
		for _, bound := range []int64{from.Add(-10*time.Minute - 48*time.Hour).Unix(), until.Add(48 * time.Hour).Unix()} {
			if !strings.Contains(w.bodies[0], fmt.Sprintf(`"value":%d`, bound)) {
				t.Errorf("search %s lacks %d", w.bodies[0], bound)
			}
		}
	})
}

// Rows come newest first, so the first one older than the window's start ends the read, whatever
// pages Intercom still offers.
func TestAWindowEndsAtTheFirstOlderContact(t *testing.T) {
	from, until := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	row := func(id string, at time.Time) string {
		return fmt.Sprintf(`{"id":%q,"role":"user","email":"%s@example.com","updated_at":%d}`, id, id, at.Unix())
	}
	page := func(rows ...string) string {
		return `{"data":[` + strings.Join(rows, ",") + `],"pages":{"next":{"starting_after":"next-page"}}}`
	}
	window := &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339), UpdatedUntil: until.Format(time.RFC3339)}
	const sorted = `"sort":{"field":"updated_at","order":"descending"}`
	each(t, func() *workspace {
		return &workspace{answers: map[string]string{search: page(row("new", from), row("old", from.Add(-time.Hour)))}}
	}, func(t *testing.T, executor integrations.Executor, w *workspace) {
		got := read(t, executor, "", window)
		if !got.GetComplete() || len(got.GetCheckpoint()) != 0 || len(got.GetOperations()) != 1 {
			t.Errorf("page = %v", got)
		}
		// A whole import has no start to end at.
		if all := read(t, executor, "", nil); all.GetComplete() || string(all.GetCheckpoint()) != "next-page" || len(all.GetOperations()) != 2 {
			t.Errorf("page = %v", all)
		}
	})
	each(t, func() *workspace { return &workspace{answers: map[string]string{search: page(row("new", from))}} },
		func(t *testing.T, executor integrations.Executor, w *workspace) {
			if got := read(t, executor, "this-page", window); got.GetComplete() || string(got.GetCheckpoint()) != "next-page" {
				t.Errorf("page = %v", got)
			}
			if !strings.Contains(w.bodies[0], sorted) {
				t.Errorf("search = %s", w.bodies[0])
			}
		})
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	for status, want := range map[int]v1.IssueKind{
		401: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		429: v1.IssueKind_ISSUE_KIND_THROTTLED, 500: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *workspace { return &workspace{status: map[string]int{search: status}} },
			func(t *testing.T, executor integrations.Executor, _ *workspace) {
				if page := read(t, executor, "", nil); page.GetIssue().GetKind() != want || page.GetComplete() {
					t.Errorf("%d: page = %v", status, page)
				}
			})
	}
}

func send(t *testing.T, executor integrations.Executor, method, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	request := &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion}, Method: method, Url: "https://example.com/hook", Body: []byte(body),
		Settings: map[string]string{"clientSecret": secret},
	}
	if signature != "" {
		request.Headers = []*v1.CallbackHeader{{Name: "X-Hub-Signature", Values: [][]byte{[]byte(signature)}}}
	}
	reply, err := executor.VerifyCallback(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func sign(key, body string) string {
	mac := hmac.New(sha1.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	return "sha1=" + hex.EncodeToString(mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return send(t, executor, http.MethodPost, sign(secret, body), body)
}

func note(topic, item string) string {
	return fmt.Sprintf(`{"type":"notification_event","app_id":"a86dr8yl","id":"notif_78c122d0","topic":%q,"delivery_attempts":1,
		"first_sent_at":1392731392,"created_at":1392731331,"data":{"type":"notification_event_data","item":%s}}`, topic, item)
}

const (
	talk = `{"type":"conversation","id":"147","title":"private title","source":{"type":"email","subject":"private subject","body":"private body",
		"author":{"type":"user","id":"5ba682d2","email":"ada@example.com"}},"contacts":{"type":"contact.list","contacts":[{"type":"contact","id":"5ba682d2"}]}}`
	ticket = `{"type":"ticket","id":"200","category":"Customer","ticket_attributes":{"_default_title_":"private title"},
		"contacts":{"type":"contact.list","contacts":[{"type":"contact","id":"5ba682d2"}]}}`
)

func TestWhichNotificationsAreReported(t *testing.T) {
	verified, unsupported := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	for name, test := range map[string]struct {
		body    string
		outcome v1.CallbackOutcome
		kind    string
		id      string
	}{
		"a conversation opened": {note("conversation.user.created", talk), verified, "opened", "147"},
		"a conversation closed": {note("conversation.admin.closed", talk), verified, "closed", "147"},
		"a ticket opened":       {note("ticket.created", ticket), verified, "opened", "200"},
		"a ticket closed":       {note("ticket.closed", `{"type":"notification_event_data","ticket":`+ticket+`}`), verified, "closed", "200"},
		"a ticket of the team":  {note("ticket.created", strings.Replace(ticket, "Customer", "Back-office", 1)), unsupported, "", ""},
		"the test ping":         {`{"type":"notification_event","topic":"ping","data":{"item":{"type":"ping"}}}`, unsupported, "", ""},
		"a reply":               {note("conversation.user.replied", talk), unsupported, "", ""},
		"not JSON":              {`ping`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, "", ""},
		"no id":                 {`{"topic":"ticket.created","created_at":1,"data":{"item":` + ticket + `}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *workspace { return &workspace{} }, func(t *testing.T, executor integrations.Executor, _ *workspace) {
				reply := deliver(t, executor, test.body)
				references := reply.GetBusinessEvents().GetNotificationReferences()
				if reply.GetOutcome() != test.outcome || (test.kind != "") != (len(references) == 1) {
					t.Fatalf("reply = %v", reply)
				}
				if test.kind == "" {
					return
				}
				if reference := references[0]; reference.GetKind() != test.kind || reference.GetDeliveryId() != "notif_78c122d0" || reference.GetId() != test.id ||
					strings.Contains(string(reference.GetFacts()), "private") || reference.GetPerson() != nil {
					t.Errorf("reference = %v", reference)
				}
				retry := deliver(t, executor, strings.Replace(test.body, `"delivery_attempts":1`, `"delivery_attempts":2`, 1))
				if retry.GetBusinessEvents().GetNotificationReferences()[0].GetDeliveryId() != "notif_78c122d0" {
					t.Errorf("a retry is another delivery: %v", retry)
				}
			})
		})
	}
}

func TestAConversationOfSeveralPeopleIsIgnored(t *testing.T) {
	group := strings.Replace(talk, `[{"type":"contact","id":"5ba682d2"}]`, `[{"id":"5ba682d2"},{"id":"other"}]`, 1)
	each(t, func() *workspace { return &workspace{} }, func(t *testing.T, executor integrations.Executor, _ *workspace) {
		events := deliver(t, executor, note("conversation.admin.closed", group)).GetBusinessEvents()
		if len(events.GetNotificationReferences()) != 0 || events.GetDeliveryId() != "notif_78c122d0" || events.GetOperations()[0].GetIgnore() == nil {
			t.Errorf("events = %v", events)
		}
	})
}

func TestForgedAndUnsignedNotificationsAreRefused(t *testing.T) {
	body := note("ticket.created", ticket)
	each(t, func() *workspace { return &workspace{} }, func(t *testing.T, executor integrations.Executor, _ *workspace) {
		for _, signature := range []string{"", sign("guess", body), sign(secret, body+" "), "sha1=00"} {
			if reply := send(t, executor, http.MethodPost, signature, body); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC || reply.GetResult() != nil {
				t.Errorf("%q: reply = %v", signature, reply)
			}
		}
		// The check of the address before it is saved is not signed and carries nothing.
		reply := send(t, executor, http.MethodHead, "", "")
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || reply.GetChallenge().GetStatusCode() != http.StatusOK || reply.GetBusinessEvents() != nil {
			t.Errorf("reply = %v", reply)
		}
	})
}

func TestAnEventIsAboutItsContact(t *testing.T) {
	const person = "GET /contacts/5ba682d2"
	for name, test := range map[string]struct {
		contact string
		status  int
		check   func(t *testing.T, reply *v1.ResolveNotificationResponse)
	}{
		"with an email": {`{"type":"contact","id":"5ba682d2","role":"lead","email":"ada@example.com","name":"Ada"}`, 0, func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			items := reply.GetOperations().GetItems()
			if len(items) != 2 {
				t.Fatalf("reply = %v", reply)
			}
			var traits, properties map[string]any
			_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
			_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
			if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada]" || items[0].GetUserId() != "" || items[1].GetTrack().GetAction() != "Conversation Closed" ||
				fmt.Sprint(properties) != "map[channel:email conversationId:147]" || items[1].GetMessageId() != "notif_78c122d0" ||
				items[1].GetOccurredAt().GetSeconds() != 1392731331 {
				t.Errorf("items = %v", items)
			}
		}},
		"without an email": {`{"id":"5ba682d2","role":"user"}`, 0, func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			if reply.GetOperations().GetItems()[0].GetIgnore() == nil {
				t.Errorf("reply = %v", reply)
			}
		}},
		"merged": {`{}`, 410, func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			if reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
				t.Errorf("reply = %v", reply)
			}
		}},
		"out of the app's sight": {`{}`, 403, func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			if reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
				t.Errorf("reply = %v", reply)
			}
		}},
		"throttled": {`{}`, 429, func(t *testing.T, reply *v1.ResolveNotificationResponse) {
			if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || reply.GetResult() != nil {
				t.Errorf("reply = %v", reply)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *workspace {
				return &workspace{answers: map[string]string{person: test.contact}, status: map[string]int{person: test.status}}
			}, func(t *testing.T, executor integrations.Executor, _ *workspace) {
				reference := deliver(t, executor, note("conversation.admin.closed", talk)).GetBusinessEvents().GetNotificationReferences()[0]
				reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
					Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion, Id: "a86dr8yl", Access: integrations.ByCredentials(credentials)}, Reference: reference,
				})
				if err != nil {
					t.Fatal(err)
				}
				test.check(t, reply)
			})
		})
	}
}

func TestEachObjectHasItsOwnFacts(t *testing.T) {
	const person = "GET /contacts/5ba682d2"
	for topic, want := range map[string]struct{ item, action, id string }{
		"conversation.user.created": {talk, "Conversation Opened", "conversationId"},
		"conversation.admin.closed": {talk, "Conversation Closed", "conversationId"},
		"ticket.created":            {ticket, "Ticket Opened", "ticketId"},
		"ticket.closed":             {`{"ticket":` + ticket + `}`, "Ticket Closed", "ticketId"},
	} {
		each(t, func() *workspace {
			return &workspace{answers: map[string]string{person: `{"id":"5ba682d2","role":"user","email":"ada@example.com"}`}}
		}, func(t *testing.T, executor integrations.Executor, _ *workspace) {
			reference := deliver(t, executor, note(topic, want.item)).GetBusinessEvents().GetNotificationReferences()[0]
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
				Account: &v1.Account{ProviderId: intercom.ID, SettingsVersion: intercom.SettingsVersion, Id: "a86dr8yl", Access: integrations.ByCredentials(credentials)}, Reference: reference,
			})
			if err != nil || len(reply.GetOperations().GetItems()) != 2 {
				t.Fatal(reply, err)
			}
			track := reply.GetOperations().GetItems()[1].GetTrack()
			var properties map[string]any
			_ = json.Unmarshal(track.GetPropertiesJson(), &properties)
			if track.GetAction() != want.action || properties[want.id] == nil || properties["object"] != nil {
				t.Errorf("%s: %s %v", topic, track.GetAction(), properties)
			}
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	transport := &workspace{host: "api.eu.intercom.io", answers: map[string]string{me: app, list: `{"data":[]}`}}
	if err := registry.Register(intercom.New(&http.Client{Transport: transport})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, intercom.ID,
		func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
			if report := check(t, executor, example.Account); report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v", report)
			}
		})
}

func TestAPageWithoutItsListIsNotTheEnd(t *testing.T) {
	for body, complete := range map[string]bool{`{"data":[],"pages":{}}`: true, `{"pages":{}}`: false} {
		each(t, func() *workspace { return &workspace{answers: map[string]string{search: body}} },
			func(t *testing.T, executor integrations.Executor, _ *workspace) {
				if page := read(t, executor, "", nil); page.GetComplete() != complete || (page.GetIssue() == nil) != complete {
					t.Errorf("%s: page = %v", body, page)
				}
			})
	}
}
