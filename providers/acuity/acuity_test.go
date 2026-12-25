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
	if err := registry.Register(acuity.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func signed(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		ProviderId: acuity.ID, SettingsVersion: 1, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingKey": key},
		Headers:  []*v1.CallbackHeader{{Name: "X-Acuity-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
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
	response, err := executor.(integrations.NotificationResolver).ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		ProviderId: acuity.ID, SettingsVersion: 1, AccountId: bound, Credentials: credentials, Reference: ref,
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
		if one, two := reference(t, executor, "rescheduled"), reference(t, executor, "rescheduled"); one.GetDeliveryId() == two.GetDeliveryId() {
			t.Errorf("%s: two reschedulings share a delivery id", kind)
		}
	}
}

func TestResolve(t *testing.T) {
	const times = `"endTime":"2026-12-28T15:30:00Z","eventTypeId":"7","eventTypeName":"Intro call","startTime":"2026-12-28T15:00:00Z"}`
	for name, one := range map[string]struct {
		sent, action, id, at string
		replacements         []string
	}{
		"booked":      {sent: "scheduled", action: "Meeting Booked", id: "acuity-54321-booked", at: "2026-12-20T10:00:00Z"},
		"rescheduled": {sent: "rescheduled", action: "Meeting Rescheduled", id: "acuity-54321-rescheduled-1798470000"},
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
				if name == "booked" && string(items[1].GetTrack().GetPropertiesJson()) != "{"+times {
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
		issue   v1.CheckIssue
		reason  bool
	}{
		"deleted":         {answer: reply{404, `{}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad request":     {answer: reply{400, `{}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"no email":        {answer: reply{200, `{"id":54321}`}, reason: true},
		"another account": {bound: "7", issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS},
		"throttled":       {answer: reply{429, ``}, issue: v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"not JSON":        {answer: reply{200, `<html>`}, issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"redirect":        {answer: reply{302, ``}, issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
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
			if got.GetIssue() != one.issue || got.GetIgnored() != one.ignored ||
				(one.reason && (len(items) != 1 || items[0].GetIgnore() == nil)) {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
	}
}

func importRequest(checkpoint []byte, before string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		ProviderId: acuity.ID, SettingsVersion: 1, AccountId: account, Credentials: credentials,
		StreamId: "appointments", SyncMode: "backfill", Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: before},
	}
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	response, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestImport(t *testing.T) {
	// 200 appointments and one more, over two days.
	var rows []string
	for i := 1; i <= 201; i++ {
		day := "2026-12-01"
		if i > 100 {
			day = "2026-12-02"
		}
		rows = append(rows, `{"id":`+strconv.Itoa(i)+`,"email":"jordan@example.com","datetime":"`+day+
			`T10:00:00-0500","datetimeCreated":"2026-11-20T10:00:00-0500"}`)
	}
	rows[0] = strings.Replace(rows[0], "{", `{"noShow":true,"canceled":true,`, 1)
	rows[1] = `{"id":2,"datetime":"2026-12-01T10:00:00-0500"}`
	list := func(rows []string) reply { return reply{200, "[" + strings.Join(rows, ",") + "]"} }

	s := newService(t)
	for kind, executor := range s.executors(t) {
		s.replies["GET /appointments"] = []reply{list(rows[:200]), list(rows)}
		s.queries["GET /appointments"] = nil
		first := read(t, executor, importRequest(nil, ""))
		if first.GetComplete() || len(first.GetOperations()) != 201 {
			t.Fatalf("%s: %v %d", kind, first.GetComplete(), len(first.GetOperations()))
		}
		ids := []string{first.GetOperations()[0].GetEvent().GetMessageId(), first.GetOperations()[1].GetEvent().GetMessageId()}
		if !slices.Equal(ids, []string{"acuity-1-booked", "acuity-1-noshow"}) || first.GetOperations()[2].GetSkipped().GetExternalId() != "2" {
			t.Errorf("%s: %v %v", kind, ids, first.GetOperations()[2])
		}
		last := read(t, executor, importRequest(first.GetCheckpoint(), ""))
		if !last.GetComplete() || len(last.GetOperations()) != 1 || last.GetOperations()[0].GetEvent().GetMessageId() != "acuity-201-booked" {
			t.Errorf("%s: %v", kind, last)
		}
		queries := s.queries["GET /appointments"]
		for _, want := range []string{"showall=true", "excludeForms=true", "direction=ASC", "minDate=2026-12-01", "max=400"} {
			if !strings.Contains(queries[1], want) {
				t.Errorf("%s: %s lacks %s", kind, queries[1], want)
			}
		}
		s.replies["GET /appointments"] = []reply{list(rows[:1])}
		// The booking was made before the bound, the appointment was to start after it.
		bounded := read(t, executor, importRequest(nil, "2026-12-01T00:00:00Z"))
		if len(bounded.GetOperations()) != 1 || bounded.GetOperations()[0].GetEvent().GetTrack().GetAction() != "Meeting Booked" {
			t.Errorf("%s: %v", kind, bounded)
		}
		if none := read(t, executor, importRequest(nil, "2026-11-20T15:00:00Z")); len(none.GetOperations()) != 0 {
			t.Errorf("%s: the end is not exclusive: %v", kind, none)
		}
		other := importRequest(nil, "")
		other.AccountId = "7"
		if got := read(t, executor, other); got.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func check(t *testing.T, executor integrations.Executor, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: acuity.ID, SettingsVersion: 1, Credentials: values,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestStatuses(t *testing.T) {
	for status, want := range map[int]v1.CheckIssue{
		401: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS, 403: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED,
		404: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, 429: v1.CheckIssue_CHECK_ISSUE_THROTTLED,
		500: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, 302: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE,
		200: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE,
	} {
		s := newService(t)
		s.replies["GET /me"] = []reply{{status, `<p>jordan@example.com ` + key}}
		for kind, executor := range s.executors(t) {
			got := check(t, executor, credentials)
			if got.GetIssue() != want || strings.Contains(got.String(), key) {
				t.Errorf("%s %d: %v", kind, status, got)
			}
			if got := read(t, executor, importRequest(nil, "")); got.GetIssue() != want {
				t.Errorf("%s %d: import %v", kind, status, got)
			}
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
		executor := s.executors(t)[kind].(integrations.TopicSubscriber)
		set := func(active bool) *v1.TopicSubscriptionResponse {
			response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
				ProviderId: acuity.ID, SettingsVersion: 1, AccountId: account, TopicId: "appointments", Url: address,
				Active: active, Credentials: credentials,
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
		if got.GetIssue() != 0 || got.GetVerificationSettings()["signingKey"] != key {
			t.Errorf("%s: %v", kind, got)
		}
		want := []string{"GET /me", "GET /webhooks", "DELETE /webhooks/2", "POST /webhooks", "POST /webhooks"}
		if !slices.Equal(s.sent, want) || !strings.Contains(s.bodies[0], `"appointment.rescheduled"`) ||
			!strings.Contains(s.bodies[1], `"appointment.canceled"`) {
			t.Errorf("%s: %v %v", kind, s.sent, s.bodies)
		}
		s.sent = nil
		s.replies["DELETE /webhooks/1"] = []reply{{404, ""}}
		if got := set(false); got.GetIssue() != 0 || !slices.Equal(s.sent, []string{"GET /me", "GET /webhooks", "DELETE /webhooks/1", "DELETE /webhooks/2"}) {
			t.Errorf("%s: %v %v", kind, got, s.sent)
		}
		s.replies["GET /webhooks"] = []reply{{200, `[]`}}
		s.replies["POST /webhooks"] = []reply{{400, `{}`}}
		if got := set(true); got.GetIssue() != v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED || got.GetVerificationSettings()["signingKey"] != key {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(acuity.New(&http.Client{Transport: newService(t)})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, acuity.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if got := check(t, executor, example.Account); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("response %v", got)
		}
	})
}
