package acuity_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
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
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/acuity"
)

const (
	key     = "example-api-key"
	address = "https://app.example.com/hooks/example"
	account = "1234567"
	me      = `{"id":1234567,"email":"host@example.com"}`
)

var credentials = map[string]string{"userId": account, "apiKey": key}

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	// answer, when set, stands for the lists of an account.
	answer  func(*http.Request) (string, bool)
	mutex   sync.Mutex
	replies map[string][]reply
	sent    []string
	queries map[string][]string
	bodies  []string
}

func newService(t *testing.T) *service {
	t.Helper()
	return &service{replies: map[string][]reply{
		"GET /me":                 {{200, me}},
		"GET /webhooks":           {{200, `[]`}},
		"GET /appointments":       {{200, `[]`}},
		"GET /appointments/54321": {{200, fixture(t)}},
		"POST /webhooks":          {{200, `{}`}},
	}, queries: map[string][]string{}}
}

// fixture is the appointment of testdata with each pair of old and new text replaced.
func fixture(t *testing.T, replacements ...string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/appointment.json")
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer(replacements...).Replace(string(body))
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, _ := req.BasicAuth()
	if req.URL.Host != "acuityscheduling.com" || user != account || password != key {
		return nil, fmt.Errorf("unexpected host or credentials")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/api/v1")
	s.sent = append(s.sent, call)
	s.queries[call] = append(s.queries[call], req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	got := reply{404, `{"status_code":404}`}
	if s.answer != nil {
		if body, ok := s.answer(req); ok {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}
	}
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
	registry := executor.NewRegistry()
	if err := registry.Register(acuity.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func signed(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingKey": key},
		Headers:  []*v1.CallbackHeader{{Name: "X-Acuity-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func reference(t *testing.T, executor integrations.Executor, action string) *v1.NotificationReference {
	t.Helper()
	response := verify(t, executor, signed("action="+action+"&id=54321&calendarID=3&appointmentTypeID=7", key))
	references := response.GetBusinessEvents().GetNotificationReferences()
	if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(references) != 1 {
		t.Fatalf("response %v", response)
	}
	return references[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference, bound string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCallbacks(t *testing.T) {
	for kind, executor := range newService(t).executors(t) {
		for name, one := range map[string]struct {
			req  *v1.VerifyCallbackRequest
			want v1.CallbackOutcome
		}{
			"another key":    {signed("action=scheduled&id=54321", "another"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no id":          {signed("action=scheduled", key), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"id with a path": {signed("action=scheduled&id=1%2F..", key), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"catch-all":      {signed("action=changed&id=54321", key), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"order":          {signed("action=order.completed&id=54321", key), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		} {
			if got := verify(t, executor, one.req).GetOutcome(); got != one.want {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
		first := reference(t, executor, "scheduled")
		if again := reference(t, executor, "appointment.scheduled"); first.GetDeliveryId() != again.GetDeliveryId() ||
			first.GetDeliveryId() != "acuity-54321-scheduled" || first.GetKind() != "scheduled" || first.GetPerson() != nil {
			t.Errorf("%s: %v %v", kind, first, again)
		}
		// A second rescheduling, and a cancellation marked a no-show afterwards, are resolved again.
		for _, action := range []string{"rescheduled", "canceled"} {
			if one, two := reference(t, executor, action), reference(t, executor, action); one.GetDeliveryId() == two.GetDeliveryId() {
				t.Errorf("%s: two %s deliveries share a delivery id", kind, action)
			}
		}
	}
}

func TestResolve(t *testing.T) {
	const times = `"endTime":"2026-12-28T15:30:00Z","eventTypeId":"7","eventTypeName":"Intro call","startTime":"2026-12-28T15:00:00Z"}`
	for name, one := range map[string]struct {
		sent, action, id, at string
		replacements         []string
	}{
		"booked": {sent: "scheduled", action: "Meeting Booked", id: "acuity-54321-booked", at: "2026-12-20T10:00:00Z"},
		"booked, only the documented day": {sent: "scheduled", action: "Meeting Booked", id: "acuity-54321-booked",
			at: "2026-12-20T00:00:00Z", replacements: []string{"datetimeCreated", "unknown"}},
		"moved to another calendar": {sent: "rescheduled", action: "Meeting Rescheduled",
			id: "acuity-54321-rescheduled-1798470000-4", replacements: []string{`"calendarID": 3`, `"calendarID": 4`}},
		"rescheduled": {sent: "rescheduled", action: "Meeting Rescheduled", id: "acuity-54321-rescheduled-1798470000-3"},
		"canceled":    {sent: "canceled", action: "Meeting Canceled", id: "acuity-54321-canceled"},
		"no-show": {sent: "canceled", action: "Meeting No-Show", id: "acuity-54321-noshow", at: "2026-12-21T15:00:00Z",
			replacements: []string{"2026-12-28T10:00:00-0500", "2026-12-21T10:00:00-0500", `"canceled": false`, `"canceled": true, "noShow": true`}},
	} {
		s := newService(t)
		s.replies["GET /appointments/54321"] = []reply{{200, fixture(t, one.replacements...)}}
		for kind, executor := range s.executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				ref := reference(t, executor, one.sent)
				items := resolve(t, executor, ref, account).GetOperations().GetItems()
				if len(items) != 2 || items[0].GetIdentify() == nil || items[1].GetTrack().GetAction() != one.action ||
					items[1].GetMessageId() != one.id || items[1].GetEmail() != "jordan@example.com" || items[1].GetUserId() != "" {
					t.Fatalf("%v", items)
				}
				if one.at != "" && items[1].GetOccurredAt().AsTime().Format(time.RFC3339) != one.at {
					t.Errorf("at %v", items[1].GetOccurredAt().AsTime())
				}
				if one.id == "acuity-54321-booked" && one.replacements == nil && string(items[1].GetTrack().GetPropertiesJson()) != "{"+times {
					t.Errorf("properties %s", items[1].GetTrack().GetPropertiesJson())
				}
				if got := string(items[0].GetIdentify().GetTraitsJson()); got != `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}` {
					t.Errorf("traits %s", got)
				}
			})
		}
		if !strings.Contains(s.queries["GET /appointments/54321"][0], "excludeForms=true") {
			t.Error("intake forms were asked for")
		}
	}
}

func TestResolveLeavesOut(t *testing.T) {
	for name, one := range map[string]struct {
		answer  reply
		bound   string
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
		reason  bool
	}{
		"deleted":         {answer: reply{404, `{}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad request":     {answer: reply{400, `{}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"no email":        {answer: reply{200, `{"id":54321}`}, reason: true},
		"another account": {bound: "7", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":       {answer: reply{429, ``}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		s := newService(t)
		s.replies["GET /appointments/54321"] = []reply{one.answer}
		bound := one.bound
		if bound == "" {
			bound = account
		}
		for kind, executor := range s.executors(t) {
			got := resolve(t, executor, reference(t, executor, "scheduled"), bound)
			items := got.GetOperations().GetItems()
			if got.GetIssue().GetKind() != one.issue || got.GetIgnored() != one.ignored ||
				(one.reason && (len(items) != 1 || items[0].GetIgnore() == nil)) {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
	}
}

func importRequest(checkpoint []byte, before string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
		StreamId: "appointments", SyncMode: "backfill", Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: before},
	}
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	response, err := executor.ReadImportPage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// booking is one appointment the fake account holds.
type booking struct {
	id, calendar, kind int
	day                string
}

// holds makes the service answer its list as Acuity does: filtered, in the order of the days, and cut at
// max, or at a lower cap of its own.
func (s *service) holds(all []booking) {
	s.answer = func(req *http.Request) (string, bool) {
		query := req.URL.Query()
		var rows []string
		switch {
		case strings.HasSuffix(req.URL.Path, "/calendars"), strings.HasSuffix(req.URL.Path, "/appointment-types"):
			seen := map[int]bool{}
			for _, one := range all {
				id := one.calendar
				if strings.HasSuffix(req.URL.Path, "/appointment-types") {
					id = one.kind
				}
				if !seen[id] {
					seen[id] = true
					rows = append(rows, fmt.Sprintf(`{"id":%d}`, id))
				}
			}
		case strings.HasSuffix(req.URL.Path, "/appointments"):
			limit, _ := strconv.Atoi(query.Get("max"))
			for _, one := range all {
				calendar, kind := query.Get("calendarID"), query.Get("appointmentTypeID")
				if one.day < query.Get("minDate") || (query.Has("maxDate") && one.day > query.Get("maxDate")) ||
					(calendar != "" && calendar != strconv.Itoa(one.calendar)) || (kind != "" && kind != strconv.Itoa(one.kind)) ||
					len(rows) == min(limit, 100) {
					continue
				}
				rows = append(rows, fmt.Sprintf(`{"id":%d,"email":"jordan@example.com","datetime":"%sT10:00:00-0500",`+
					`"datetimeCreated":"2026-11-20T10:00:00-0500"}`, one.id, one.day))
			}
		default:
			return "", false
		}
		return "[" + strings.Join(rows, ",") + "]", true
	}
}

// everything imports to the end and gives the appointments that were booked.
func everything(t *testing.T, executor integrations.Executor) (map[string]bool, error) {
	t.Helper()
	booked := map[string]bool{}
	var checkpoint []byte
	for range 200 {
		page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, ""))
		if err != nil {
			return booked, err
		}
		if page.GetIssue().GetKind() != 0 || len(page.GetOperations()) > 500 || len(page.GetCheckpoint()) > 8192 {
			t.Fatalf("page %v, %d operations, checkpoint of %d", page.GetIssue().GetKind(), len(page.GetOperations()), len(page.GetCheckpoint()))
		}
		for _, operation := range page.GetOperations() {
			booked[operation.GetEvent().GetMessageId()] = true
		}
		if page.GetComplete() {
			return booked, nil
		}
		checkpoint = page.GetCheckpoint()
	}
	t.Fatal("the import does not end")
	return nil, nil
}

func days(count int, day string, calendars, kinds int) []booking {
	var all []booking
	for i := range count {
		all = append(all, booking{id: 1500000000 + i, calendar: 1 + i%calendars, kind: 1 + i/calendars%kinds, day: day})
	}
	return all
}

func TestImportReadsEveryDay(t *testing.T) {
	later := func(all []booking) []booking {
		for i := range 130 {
			all = append(all, booking{id: 1600000000 + i, calendar: 1, kind: 1, day: fmt.Sprintf("2026-12-%02d", 2+i/13)})
		}
		return all
	}
	for name, all := range map[string][]booking{
		"two short days":             days(3, "2026-12-01", 1, 1),
		"exactly one full read":      days(100, "2026-12-01", 2, 1),
		"700 on a day, by calendar":  later(days(700, "2026-12-01", 8, 1)),
		"250 in a calendar, by type": later(days(250, "2026-12-01", 1, 3)),
	} {
		s := newService(t)
		s.holds(all)
		for kind, executor := range s.executors(t) {
			booked, err := everything(t, executor)
			if err != nil || len(booked) != len(all) {
				t.Errorf("%s %s: %d of %d, %v", kind, name, len(booked), len(all), err)
			}
		}
	}
}

func TestImportDayBeyondReach(t *testing.T) {
	s := newService(t)
	s.holds(days(700, "2026-12-01", 1, 1))
	for kind, executor := range s.executors(t) {
		booked, err := everything(t, executor)
		if err == nil || len(booked) != 100 {
			t.Errorf("%s: %d, %v", kind, len(booked), err)
		}
	}
}

func TestImport(t *testing.T) {
	rows := []string{
		`{"id":1,"email":"jordan@example.com","datetime":"2026-12-01T10:00:00-0500","datetimeCreated":"2026-11-20T10:00:00-0500","noShow":true,"canceled":true}`,
		`{"id":2,"datetime":"2026-12-01T10:00:00-0500"}`,
		`{"id":3,"email":"jordan@example.com","datetime":"2026-12-02T10:00:00-0500","dateCreated":"November 20, 2026"}`,
	}
	list := func(rows []string) reply { return reply{200, "[" + strings.Join(rows, ",") + "]"} }
	s := newService(t)
	for kind, executor := range s.executors(t) {
		s.replies["GET /appointments"] = []reply{list(rows), list(rows), list(rows[2:])}
		s.queries["GET /appointments"] = nil
		first := read(t, executor, importRequest(nil, ""))
		if first.GetComplete() || len(first.GetOperations()) != 4 {
			t.Fatalf("%s: %v %v", kind, first.GetComplete(), first.GetOperations())
		}
		got := first.GetOperations()
		if got[0].GetEvent().GetMessageId() != "acuity-1-booked" || got[1].GetEvent().GetMessageId() != "acuity-1-noshow" ||
			got[2].GetSkipped().GetExternalId() != "2" ||
			got[3].GetEvent().GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-11-20T00:00:00Z" {
			t.Errorf("%s: %v", kind, got)
		}
		second := read(t, executor, importRequest(first.GetCheckpoint(), ""))
		third := read(t, executor, importRequest(second.GetCheckpoint(), ""))
		if second.GetComplete() || !third.GetComplete() || len(second.GetOperations())+len(third.GetOperations()) != 0 {
			t.Errorf("%s: %v %v", kind, second, third)
		}
		queries := s.queries["GET /appointments"]
		for _, want := range []string{"showall=true", "excludeForms=true", "direction=ASC", "minDate=2026-12-01", "max=100"} {
			if !strings.Contains(queries[1], want) {
				t.Errorf("%s: %s lacks %s", kind, queries[1], want)
			}
		}
		// The booking was made before the bound, the appointment was to start after it.
		s.replies["GET /appointments"] = []reply{list(rows)}
		bounded := read(t, executor, importRequest(nil, "2026-12-01T00:00:00Z"))
		if len(bounded.GetOperations()) != 3 || bounded.GetOperations()[0].GetEvent().GetTrack().GetAction() != "Meeting Booked" {
			t.Errorf("%s: %v", kind, bounded)
		}
		if none := read(t, executor, importRequest(nil, "2026-11-20T00:00:00Z")); len(none.GetOperations()) != 1 {
			t.Errorf("%s: the end is not exclusive: %v", kind, none)
		}
		other := importRequest(nil, "")
		other.Account.Id = "7"
		if got := read(t, executor, other); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func check(t *testing.T, executor integrations.Executor, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Access: integrations.ByCredentials(values)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestARefusedRequest(t *testing.T) {
	s := newService(t)
	s.replies["GET /me"] = []reply{{404, `<p>jordan@example.com ` + key}}
	for kind, executor := range s.executors(t) {
		got := check(t, executor, credentials)
		if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED ||
			got.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN || strings.Contains(got.String(), key) {
			t.Errorf("%s: %v", kind, got)
		}
		if got := read(t, executor, importRequest(nil, "")); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			t.Errorf("%s: import %v", kind, got)
		}
	}
	for kind, executor := range newService(t).executors(t) {
		got := check(t, executor, credentials)
		if got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || got.GetAccountId() != account {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestSubscription(t *testing.T) {
	for _, kind := range []string{"embedded", "remote"} {
		s := newService(t)
		executor := s.executors(t)[kind]
		set := func(active bool) *v1.TopicSubscriptionResponse {
			response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "appointments", Url: address,
				Active: active,
			})
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		hooks := `[{"id":1,"event":"appointment.scheduled","target":"` + address + `","status":"active"},` +
			`{"id":2,"event":"appointment.canceled","target":"` + address + `","status":"disabled"},` +
			`{"id":3,"event":"appointment.scheduled","target":"https://other.example.com/","status":"active"}]`
		s.replies["GET /webhooks"] = []reply{{200, hooks}}
		s.replies["DELETE /webhooks/2"] = []reply{{204, ""}}
		got := set(true)
		if got.GetIssue().GetKind() != 0 || got.GetVerificationSettings()["signingKey"] != key {
			t.Errorf("%s: %v", kind, got)
		}
		want := []string{"GET /me", "GET /webhooks", "POST /webhooks", "POST /webhooks", "DELETE /webhooks/2"}
		if !slices.Equal(s.sent, want) || !strings.Contains(s.bodies[0], `"appointment.rescheduled"`) ||
			!strings.Contains(s.bodies[1], `"appointment.canceled"`) {
			t.Errorf("%s: %v %v", kind, s.sent, s.bodies)
		}
		s.sent = nil
		s.replies["DELETE /webhooks/1"] = []reply{{404, ""}}
		if got := set(false); got.GetIssue().GetKind() != 0 || !slices.Equal(s.sent, []string{"GET /me", "GET /webhooks", "DELETE /webhooks/2", "DELETE /webhooks/1"}) {
			t.Errorf("%s: %v %v", kind, got, s.sent)
		}
		s.replies["GET /webhooks"] = []reply{{200, `[]`}}
		s.replies["POST /webhooks"] = []reply{{400, `{}`}}
		if got := set(true); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(got.GetVerificationSettings()) != 0 {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(acuity.New(&http.Client{Transport: newService(t)})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, acuity.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if got := check(t, executor, example.Account); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("response %v", got)
		}
	})
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	s := newService(t)
	for kind, executor := range s.executors(t) {
		s.replies["GET /appointments"] = []reply{{200, `{}`}}
		missing := read(t, executor, importRequest(nil, ""))
		if missing.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || missing.GetComplete() {
			t.Errorf("%s: a missing list: %v", kind, missing)
		}
		s.replies["GET /appointments"] = []reply{{200, `[]`}}
		if empty := read(t, executor, importRequest(nil, "")); empty.GetIssue() != nil || !empty.GetComplete() {
			t.Errorf("%s: an empty list: %v", kind, empty)
		}
	}
}
