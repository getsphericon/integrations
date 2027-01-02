package acuity_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/acuity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	key     = "example-api-key"
	address = "https://app.example.com/hooks/example"
	account = "1234567"
	me      = `{"id":1234567,"email":"host@example.com"}`
)

var credentials = map[string]string{"userId": account, "apiKey": key}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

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
	queries map[string][]url.Values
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
	}, queries: map[string][]url.Values{}}
}

// fixture is the appointment of testdata after changes.
func fixture(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	body, err := os.ReadFile("testdata/appointment.json")
	require.NoError(t, err)
	if len(changes) == 0 {
		return string(body)
	}
	return jsontest.Edit(t, string(body), changes...)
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
	s.queries[call] = append(s.queries[call], req.URL.Query())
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

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(acuity.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// signed is the delivery of a form, signed with a key.
func signed(form url.Values, with string) *v1.VerifyCallbackRequest {
	body := []byte(form.Encode())
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write(body)
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: body,
		Settings: map[string]string{"signingKey": key},
		Headers:  []*v1.CallbackHeader{{Name: "X-Acuity-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return response
}

func reference(t *testing.T, executor integrations.Executor, action string) *v1.NotificationReference {
	t.Helper()
	response := verify(t, executor, signed(url.Values{
		"action": {action}, "id": {"54321"}, "calendarID": {"3"}, "appointmentTypeID": {"7"},
	}, key))
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
	references := response.GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference, bound string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	require.NoError(t, err)
	return response
}

func TestCallbackOutcomes(t *testing.T) {
	for name, one := range map[string]struct {
		req  *v1.VerifyCallbackRequest
		want v1.CallbackOutcome
	}{
		"another key":    {signed(url.Values{"action": {"scheduled"}, "id": {"54321"}}, "another"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no id":          {signed(url.Values{"action": {"scheduled"}}, key), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"id with a path": {signed(url.Values{"action": {"scheduled"}, "id": {"1/.."}}, key), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"catch-all":      {signed(url.Values{"action": {"changed"}, "id": {"54321"}}, key), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"order":          {signed(url.Values{"action": {"order.completed"}, "id": {"54321"}}, key), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return newService(t) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				assert.Equal(t, one.want, verify(t, executor, one.req).GetOutcome())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingKey": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return newService(t) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				// Anyone can sign with an empty key.
				req := signed(url.Values{"action": {"scheduled"}, "id": {"54321"}}, "")
				req.Settings = settings
				reply := verify(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestCallbackReferences(t *testing.T) {
	each(t, func() *service { return newService(t) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := reference(t, executor, "scheduled")
		assert.Equal(t, "acuity-54321-scheduled", first.GetDeliveryId())
		assert.Equal(t, "scheduled", first.GetKind())
		assert.Nil(t, first.GetPerson())
		assert.Equal(t, first.GetDeliveryId(), reference(t, executor, "appointment.scheduled").GetDeliveryId())
		// A second rescheduling, and a cancellation marked a no-show afterwards, are resolved again.
		for _, action := range []string{"rescheduled", "canceled"} {
			one, two := reference(t, executor, action), reference(t, executor, action)
			assert.NotEqual(t, one.GetDeliveryId(), two.GetDeliveryId(), action)
		}
	})
}

func TestResolve(t *testing.T) {
	for name, one := range map[string]struct {
		sent, action, id string
		// at is when it happened, empty for the moment the webhook arrived.
		at string
		// day is that of the appointment.
		day     string
		changes []jsontest.Change
	}{
		"booked": {sent: "scheduled", action: "Meeting Booked", id: "acuity-54321-booked", at: "2026-12-20T10:00:00Z", day: "2026-12-28"},
		"booked, only the documented day": {sent: "scheduled", action: "Meeting Booked", id: "acuity-54321-booked",
			at: "2026-12-20T00:00:00Z", day: "2026-12-28", changes: []jsontest.Change{jsontest.Remove("/datetimeCreated")}},
		"moved to another calendar": {sent: "rescheduled", action: "Meeting Rescheduled", id: "acuity-54321-rescheduled-1798470000-4",
			day: "2026-12-28", changes: []jsontest.Change{jsontest.Replace("/calendarID", 4)}},
		"rescheduled": {sent: "rescheduled", action: "Meeting Rescheduled", id: "acuity-54321-rescheduled-1798470000-3", day: "2026-12-28"},
		"canceled":    {sent: "canceled", action: "Meeting Canceled", id: "acuity-54321-canceled", day: "2026-12-28"},
		"no-show": {sent: "canceled", action: "Meeting No-Show", id: "acuity-54321-noshow", at: "2026-12-21T15:00:00Z", day: "2026-12-21",
			changes: []jsontest.Change{
				jsontest.Replace("/datetime", "2026-12-21T10:00:00-0500"), jsontest.Replace("/canceled", true), jsontest.Add("/noShow", true),
			}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService(t)
				s.replies["GET /appointments/54321"] = []reply{{200, fixture(t, one.changes...)}}
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				items := resolve(t, executor, reference(t, executor, one.sent), account).GetOperations().GetItems()
				require.Len(t, items, 2)
				identify, track := items[0], items[1]
				jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}`)
				assert.Equal(t, one.action, track.GetTrack().GetAction())
				assert.Equal(t, one.id, track.GetMessageId())
				assert.Equal(t, "jordan@example.com", track.GetEmail())
				assert.Empty(t, track.GetUserId())
				if at := track.GetOccurredAt().AsTime(); one.at != "" {
					assert.Equal(t, one.at, at.Format(time.RFC3339))
				} else {
					assert.WithinDuration(t, time.Now(), at, time.Minute)
				}
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(object{
					"eventTypeId": "7", "eventTypeName": "Intro call", "startTime": one.day + "T15:00:00Z", "endTime": one.day + "T15:30:00Z",
				}))
				// The intake forms are not asked for.
				assert.Equal(t, []url.Values{{"excludeForms": {"true"}}}, s.queries["GET /appointments/54321"])
			})
		})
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
		"deleted":         {answer: reply{404, `{}`}, bound: account, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad request":     {answer: reply{400, `{}`}, bound: account, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"no email":        {answer: reply{200, `{"id":54321}`}, bound: account, reason: true},
		"another account": {bound: "7", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":       {answer: reply{429, ``}, bound: account, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService(t)
				s.replies["GET /appointments/54321"] = []reply{one.answer}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := resolve(t, executor, reference(t, executor, "scheduled"), one.bound)
				assert.Equal(t, one.issue, got.GetIssue().GetKind())
				assert.Equal(t, one.ignored, got.GetIgnored())
				items := got.GetOperations().GetItems()
				if !one.reason {
					assert.Empty(t, items)
					return
				}
				require.Len(t, items, 1)
				assert.NotEmpty(t, items[0].GetIgnore().GetReason())
			})
		})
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
	require.NoError(t, err)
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
		rows := list{}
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
					rows = append(rows, object{"id": id})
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
				rows = append(rows, object{
					"id": one.id, "email": "jordan@example.com", "datetime": one.day + "T10:00:00-0500", "datetimeCreated": "2026-11-20T10:00:00-0500",
				})
			}
		default:
			return "", false
		}
		return jsontest.Of(rows), true
	}
}

// bookedIDs are the message ids of the bookings.
func bookedIDs(all []booking) map[string]bool {
	ids := map[string]bool{}
	for _, one := range all {
		ids[fmt.Sprintf("acuity-%d-booked", one.id)] = true
	}
	return ids
}

// everything imports to the end and gives the message ids of what was imported.
func everything(t *testing.T, executor integrations.Executor) (map[string]bool, error) {
	t.Helper()
	booked := map[string]bool{}
	var checkpoint []byte
	for range 200 {
		page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, ""))
		if err != nil {
			return booked, err
		}
		require.Nil(t, page.GetIssue())
		assert.LessOrEqual(t, len(page.GetOperations()), 500)
		assert.LessOrEqual(t, len(page.GetCheckpoint()), 8192)
		for _, operation := range page.GetOperations() {
			booked[operation.GetEvent().GetMessageId()] = true
		}
		if page.GetComplete() {
			return booked, nil
		}
		checkpoint = page.GetCheckpoint()
	}
	require.FailNow(t, "the import does not end")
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
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService(t)
				s.holds(all)
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				booked, err := everything(t, executor)
				require.NoError(t, err)
				assert.Equal(t, bookedIDs(all), booked)
			})
		})
	}
}

func TestImportDayBeyondReach(t *testing.T) {
	all := days(700, "2026-12-01", 1, 1)
	each(t, func() *service {
		s := newService(t)
		s.holds(all)
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		booked, err := everything(t, executor)
		// The executor keeps the adapter's own error to itself, so the last read shows what it gave up on.
		require.ErrorContains(t, err, "failed")
		queries := s.queries["GET /appointments"]
		require.NotEmpty(t, queries)
		last := queries[len(queries)-1]
		assert.Equal(t, "1", last.Get("calendarID"))
		assert.Equal(t, "1", last.Get("appointmentTypeID"))
		assert.Equal(t, bookedIDs(all[:100]), booked)
	})
}

// imported are the message ids of a page's events and "skipped id" of each record left out.
func imported(page *v1.ReadImportPageResponse) []string {
	var got []string
	for _, operation := range page.GetOperations() {
		if operation.GetSkipped() != nil {
			got = append(got, "skipped "+operation.GetSkipped().GetExternalId())
			continue
		}
		got = append(got, operation.GetEvent().GetMessageId())
	}
	return got
}

func TestImport(t *testing.T) {
	rows := list{
		object{"id": 1, "email": "jordan@example.com", "datetime": "2026-12-01T10:00:00-0500", "datetimeCreated": "2026-11-20T10:00:00-0500",
			"noShow": true, "canceled": true},
		object{"id": 2, "datetime": "2026-12-01T10:00:00-0500"},
		object{"id": 3, "email": "jordan@example.com", "datetime": "2026-12-02T10:00:00-0500", "dateCreated": "November 20, 2026"},
	}
	all, last := reply{200, jsontest.Of(rows)}, reply{200, jsontest.Of(rows[2:])}
	each(t, func() *service {
		s := newService(t)
		s.replies["GET /appointments"] = []reply{all, all, last}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, importRequest(nil, ""))
		assert.False(t, first.GetComplete())
		require.Equal(t, []string{"acuity-1-booked", "acuity-1-noshow", "skipped 2", "acuity-3-booked"}, imported(first))
		assert.Equal(t, "2026-11-20T00:00:00Z", first.GetOperations()[3].GetEvent().GetOccurredAt().AsTime().Format(time.RFC3339))
		second := read(t, executor, importRequest(first.GetCheckpoint(), ""))
		assert.False(t, second.GetComplete())
		assert.Empty(t, second.GetOperations())
		third := read(t, executor, importRequest(second.GetCheckpoint(), ""))
		assert.True(t, third.GetComplete())
		assert.Empty(t, third.GetOperations())
		queries := s.queries["GET /appointments"]
		require.Len(t, queries, 3)
		assert.Equal(t, url.Values{
			"showall": {"true"}, "excludeForms": {"true"}, "direction": {"ASC"}, "minDate": {"2026-12-01"}, "max": {"100"},
		}, queries[1])
		// The booking was made before the bound, the appointment was to start after it.
		s.replies["GET /appointments"] = []reply{all}
		bounded := read(t, executor, importRequest(nil, "2026-12-01T00:00:00Z"))
		require.Equal(t, []string{"acuity-1-booked", "skipped 2", "acuity-3-booked"}, imported(bounded))
		assert.Equal(t, "Meeting Booked", bounded.GetOperations()[0].GetEvent().GetTrack().GetAction())
		// The end is exclusive.
		assert.Equal(t, []string{"skipped 2"}, imported(read(t, executor, importRequest(nil, "2026-11-20T00:00:00Z"))))
		other := importRequest(nil, "")
		other.Account.Id = "7"
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, read(t, executor, other).GetIssue().GetKind())
	})
}

func check(t *testing.T, executor integrations.Executor, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Access: integrations.ByCredentials(values)},
	})
	require.NoError(t, err)
	return response
}

func TestConnectionIsNamedByTheAccount(t *testing.T) {
	each(t, func() *service { return newService(t) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		got := check(t, executor, credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, got.GetAccess())
		assert.Equal(t, account, got.GetAccountId())
	})
}

func TestARefusedRequest(t *testing.T) {
	each(t, func() *service {
		s := newService(t)
		s.replies["GET /me"] = []reply{{404, `<p>jordan@example.com ` + key}}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		got := check(t, executor, credentials)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, got.GetIssue().GetKind())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, got.GetAccess())
		assert.NotContains(t, got.String(), key)
		assert.NotContains(t, got.String(), "jordan@example.com")
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, read(t, executor, importRequest(nil, "")).GetIssue().GetKind())
	})
}

func TestSubscription(t *testing.T) {
	hook := func(id int, event, target, status string) object {
		return object{"id": id, "event": event, "target": target, "status": status}
	}
	each(t, func() *service {
		s := newService(t)
		s.replies["GET /webhooks"] = []reply{{200, jsontest.Of(list{
			hook(1, "appointment.scheduled", address, "active"),
			hook(2, "appointment.canceled", address, "disabled"),
			hook(3, "appointment.scheduled", "https://other.example.com/", "active"),
		})}}
		s.replies["DELETE /webhooks/2"] = []reply{{204, ""}}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		set := func(active bool) *v1.TopicSubscriptionResponse {
			response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: acuity.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "appointments", Url: address,
				Active: active,
			})
			require.NoError(t, err)
			return response
		}
		made := set(true)
		assert.Nil(t, made.GetIssue())
		assert.Equal(t, key, made.GetVerificationSettings()["signingKey"])
		assert.Equal(t, []string{"GET /me", "GET /webhooks", "POST /webhooks", "POST /webhooks", "DELETE /webhooks/2"}, s.sent)
		require.Len(t, s.bodies, 2)
		jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{"event": "appointment.rescheduled", "target": address}))
		jsontest.Same(t, []byte(s.bodies[1]), jsontest.Of(object{"event": "appointment.canceled", "target": address}))

		s.sent = nil
		s.replies["DELETE /webhooks/1"] = []reply{{404, ""}}
		assert.Nil(t, set(false).GetIssue())
		assert.Equal(t, []string{"GET /me", "GET /webhooks", "DELETE /webhooks/2", "DELETE /webhooks/1"}, s.sent)

		s.replies["GET /webhooks"] = []reply{{200, `[]`}}
		s.replies["POST /webhooks"] = []reply{{400, `{}`}}
		full := set(true)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, full.GetIssue().GetKind())
		assert.Empty(t, full.GetVerificationSettings())
	})
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(acuity.New(&http.Client{Transport: newService(t)})))
	integrationstest.SettingsVersions(t, registry, acuity.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, example.Account).GetAccess())
	})
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	each(t, func() *service { return newService(t) }, func(t *testing.T, executor integrations.Executor, s *service) {
		s.replies["GET /appointments"] = []reply{{200, `{}`}}
		missing := read(t, executor, importRequest(nil, ""))
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, missing.GetIssue().GetKind())
		assert.False(t, missing.GetComplete())
		s.replies["GET /appointments"] = []reply{{200, `[]`}}
		empty := read(t, executor, importRequest(nil, ""))
		assert.Nil(t, empty.GetIssue())
		assert.True(t, empty.GetComplete())
	})
}
