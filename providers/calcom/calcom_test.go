package calcom_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/calcom"
)

const (
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address = "https://app.example.com/hooks/example"
	me      = `{"status":"success","data":{"uuid":"0b9c6a1e-0000-4000-8000-000000000001","email":"host@example.com"}}`
	account = "0b9c6a1e-0000-4000-8000-000000000001"
	found   = `{"status":"success","data":{"uid":"UID1","status":"accepted","start":"2026-12-28T15:00:00.000Z","end":"2026-12-28T15:30:00.000Z","eventType":{"id":42,"slug":"intro"},"attendees":[{"email":"jordan@example.com","name":"Jordan Rivera","absent":true}]}}`
	title   = `{"status":"success","data":{"id":42,"title":"Intro call"}}`
	empty   = `{"status":"success","data":[],"pagination":{"nextCursor":null,"hasMore":false}}`
)

var credentials = map[string]string{"apiKey": "cal_example"}

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex    sync.Mutex
	replies  map[string][]reply
	sent     []string
	queries  map[string][]string
	versions map[string]string
	bodies   map[string]string
}

func newService() *service {
	return &service{replies: map[string][]reply{
		"GET /v2/me":             {{200, me}},
		"GET /v2/webhooks":       {{200, `{"status":"success","data":[]}`}},
		"GET /v2/bookings":       {{200, empty}},
		"GET /v2/bookings/UID1":  {{200, found}},
		"GET /v2/event-types/42": {{200, title}},
		"POST /v2/webhooks":      {{201, `{}`}},
	}}
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.cal.com" || req.Header.Get("Authorization") != "Bearer cal_example" {
		return nil, fmt.Errorf("unexpected host or key")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + req.URL.Path
	s.sent = append(s.sent, call)
	if s.queries == nil {
		s.queries, s.versions, s.bodies = map[string][]string{}, map[string]string{}, map[string]string{}
	}
	s.queries[call] = append(s.queries[call], req.URL.RawQuery)
	s.versions[call] = req.Header.Get("cal-api-version")
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = string(body)
	}
	got := reply{404, `{"status":"error"}`}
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
	if err := registry.Register(calcom.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func signed(body []byte, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write(body)
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: body,
		Settings: map[string]string{"webhookSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "X-Cal-Signature-256", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}}},
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

const times = `"endTime":"2026-12-28T15:30:00Z","eventTypeId":"42","eventTypeName":"Intro call","startTime":"2026-12-28T15:00:00Z"}`

func TestDeliveries(t *testing.T) {
	for name, want := range map[string]struct{ action, id, properties string }{
		"booked":      {"Meeting Booked", "calcom-UID1-booked", "{" + times},
		"rescheduled": {"Meeting Rescheduled", "calcom-UID2-booked", "{" + times},
		"canceled":    {"Meeting Canceled", "calcom-UID1-canceled", `{"canceledBy":"host",` + times},
		"seated":      {"Meeting Booked", "calcom-UID1-booked-seat-jordan", "{" + times},
	} {
		for kind, executor := range newService().executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				response := verify(t, executor, signed(fixture(t, name), secret))
				events := response.GetBusinessEvents()
				operations := events.GetOperations()
				// The guest the booker named has no event.
				if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(operations) != 2 {
					t.Fatalf("response %v", response)
				}
				track := operations[1]
				id := track.GetMessageId()
				if id != want.id {
					t.Errorf("id %s", id)
				}
				if events.GetDeliveryId() != id || track.GetEmail() != "jordan@example.com" || track.GetUserId() != "" ||
					track.GetTrack().GetAction() != want.action || string(track.GetTrack().GetPropertiesJson()) != want.properties ||
					track.GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-12-20T10:00:00Z" {
					t.Errorf("track %v %s", track, track.GetTrack().GetPropertiesJson())
				}
				if again := verify(t, executor, signed(fixture(t, name), secret)); again.GetBusinessEvents().GetDeliveryId() != id {
					t.Errorf("retry %v", again)
				}
			})
		}
	}
}

func TestRefusedAndIgnoredDeliveries(t *testing.T) {
	for kind, executor := range newService().executors(t) {
		t.Run(kind, func(t *testing.T) {
			body := fixture(t, "booked")
			unsigned := signed(body, secret)
			unsigned.Headers[0].Values = [][]byte{[]byte("no-secret-provided")}
			altered := signed(body, secret)
			altered.Body = []byte(strings.Replace(string(body), "jordan@", "mallory@", 1))
			for name, req := range map[string]*v1.VerifyCallbackRequest{
				"forged": signed(body, "another-webhook-secret"), "unsigned": unsigned, "altered": altered,
			} {
				if got := verify(t, executor, req).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
					t.Errorf("%s: %v", name, got)
				}
			}
			for body, want := range map[string]v1.CallbackOutcome{
				`{"triggerEvent":"PING","createdAt":"2026-12-20T10:00:00Z","payload":{}}`: v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
				`not JSON`: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
				`{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{}}`: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
			} {
				if got := verify(t, executor, signed([]byte(body), secret)).GetOutcome(); got != want {
					t.Errorf("%s: %v", body, got)
				}
			}
			phone := `{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1","attendees":[{"email":"15550100@sms.cal.com","phoneNumber":"+15550100","name":"Jordan"}]}}`
			operations := verify(t, executor, signed([]byte(phone), secret)).GetBusinessEvents().GetOperations()
			if len(operations) != 2 || operations[1].GetEmail() != "" || operations[1].GetPhone() != "+15550100" {
				t.Errorf("phone booking: %v", operations)
			}
			nobody := `{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1","attendees":[]}}`
			for name, body := range map[string][]byte{
				"nobody":   []byte(nobody),
				"unmarked": []byte(strings.Replace(string(fixture(t, "no_show")), `"noShow": true`, `"noShow": false`, 1)),
			} {
				got := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetOperations()
				if len(got) != 1 || got[0].GetIgnore().GetReason() == "" {
					t.Errorf("%s: %v", name, got)
				}
			}
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestNoShow(t *testing.T) {
	s := newService()
	for kind, executor := range s.executors(t) {
		references := verify(t, executor, signed(fixture(t, "no_show"), secret)).GetBusinessEvents().GetNotificationReferences()
		if len(references) != 1 || references[0].GetPerson().GetEmail() != "jordan@example.com" || references[0].GetId() != "UID1" ||
			strings.Contains(references[0].GetDeliveryId(), "jordan") {
			t.Fatalf("%s: %v", kind, references)
		}
		operations := resolve(t, executor, references[0]).GetOperations().GetItems()
		if len(operations) != 2 {
			t.Fatalf("%s: %v", kind, operations)
		}
		track := operations[1]
		if track.GetTrack().GetAction() != "Meeting No-Show" || track.GetMessageId() != "calcom-UID1-noshow" ||
			track.GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-12-28T15:00:00Z" ||
			string(track.GetTrack().GetPropertiesJson()) != "{"+times {
			t.Errorf("%s: %v %s", kind, track, track.GetTrack().GetPropertiesJson())
		}
	}
	if s.versions["GET /v2/bookings/UID1"] != "2026-02-25" || s.versions["GET /v2/event-types/42"] != "2026-06-12" {
		t.Errorf("versions %v", s.versions)
	}
	gone := &v1.NotificationReference{Kind: "no-show", Id: "GONE", DeliveryId: "d", Facts: []byte(`{"e":"jordan@example.com"}`)}
	for kind, executor := range s.executors(t) {
		if got := resolve(t, executor, gone).GetIgnored(); got != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func check(t *testing.T, executor integrations.Executor, held map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(),
		&v1.CheckConnectionRequest{Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Access: integrations.ByCredentials(held)}})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func importRequest(checkpoint []byte, before string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "bookings", SyncMode: "backfill",
		Checkpoint: checkpoint, Window: &v1.ImportReadWindow{OccurredBefore: before},
	}
}

func TestARefusedRequest(t *testing.T) {
	s := newService()
	s.replies["GET /v2/me"] = []reply{{404, `jordan@example.com`}}
	for kind, executor := range s.executors(t) {
		got := check(t, executor, credentials)
		if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || got.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN {
			t.Errorf("%s: %v", kind, got)
		}
		page, err := executor.ReadImportPage(t.Context(), importRequest(nil, ""))
		if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			t.Errorf("%s import: %v %v", kind, page, err)
		}
	}
	if slices.ContainsFunc(s.sent, func(call string) bool { return call != "GET /v2/me" }) {
		t.Errorf("sent %v", s.sent)
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, held map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "bookings", Url: address, Active: active,
		VerificationSettings: held,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestSubscription(t *testing.T) {
	held := map[string]string{"webhookSecret": secret}
	listed := `{"status":"success","data":[{"id":"hook-1","subscriberUrl":"` + address + `"},{"id":7,"subscriberUrl":"https://other.example.com/"}]}`
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService()
			got := subscribe(t, s.executors(t)[kind], true, held)
			body := s.bodies["POST /v2/webhooks"]
			if got.GetIssue().GetKind() != 0 || len(got.GetVerificationSettings()) != 0 || !strings.Contains(body, secret) || !strings.Contains(body, address) ||
				!strings.Contains(body, "BOOKING_NO_SHOW_UPDATED") {
				t.Errorf("created: %v %s", got, body)
			}

			s = newService()
			s.replies["GET /v2/webhooks"] = []reply{{200, listed}}
			s.replies["PATCH /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
			got = subscribe(t, s.executors(t)[kind], true, held)
			if got.GetIssue().GetKind() != 0 || len(got.GetVerificationSettings()) != 0 ||
				!strings.Contains(s.bodies["PATCH /v2/webhooks/hook-1"], secret) ||
				// A webhook made with fewer triggers gets them all.
				!strings.Contains(s.bodies["PATCH /v2/webhooks/hook-1"], "BOOKING_SEAT_ACCEPTED") || slices.Contains(s.sent, "POST /v2/webhooks") {
				t.Errorf("kept: %v %v", got, s.sent)
			}

			s = newService()
			s.replies["GET /v2/webhooks"] = []reply{{200, listed}}
			s.replies["DELETE /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
			got = subscribe(t, s.executors(t)[kind], false, held)
			if got.GetIssue().GetKind() != 0 || !slices.Equal(s.sent, []string{"GET /v2/webhooks", "DELETE /v2/webhooks/hook-1"}) {
				t.Errorf("removed: %v %v", got, s.sent)
			}

			s = newService()
			s.replies["POST /v2/webhooks"] = []reply{{409, ``}}
			if got = subscribe(t, s.executors(t)[kind], true, held); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("taken: %v", got)
			}

			s = newService()
			s.replies["POST /v2/webhooks"] = []reply{{429, ``}}
			got = subscribe(t, s.executors(t)[kind], true, held)
			if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || len(got.GetVerificationSettings()) != 0 {
				t.Errorf("refused: %v", got)
			}
		})
	}
}

// The pages shift when a webhook is made between two reads, so ours may come on both.
func TestAWebhookListedTwiceIsKept(t *testing.T) {
	ours := `{"id":"hook-1","subscriberUrl":"` + address + `"}`
	var rows []string
	for i := range 249 {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"subscriberUrl":"https://other.example.com/"}`, i+1))
	}
	for _, kind := range []string{"embedded", "remote"} {
		s := newService()
		s.replies["GET /v2/webhooks"] = []reply{{200, `{"data":[` + strings.Join(rows, ",") + "," + ours + `]}`}, {200, `{"data":[` + ours + `]}`}}
		s.replies["PATCH /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
		got := subscribe(t, s.executors(t)[kind], true, map[string]string{"webhookSecret": secret})
		if got.GetIssue() != nil || !slices.Equal(s.sent, []string{"GET /v2/webhooks", "GET /v2/webhooks", "PATCH /v2/webhooks/hook-1"}) {
			t.Errorf("%s: %v after %v", kind, got, s.sent)
		}
	}
}

func listed(uid, status, extra string) string {
	return `{"uid":"` + uid + `","status":"` + status + `","start":"2026-12-28T15:00:00.000Z","end":"2026-12-28T15:30:00.000Z",` +
		`"createdAt":"2026-12-20T10:00:00.000Z","updatedAt":"2026-12-21T09:00:00.000Z","eventType":{"id":42,"slug":"intro"},` +
		`"hosts":[{"uuid":"` + account + `","email":"host@example.com"}]` + extra + `}`
}

func TestImport(t *testing.T) {
	jordan := `,"attendees":[{"email":"jordan@example.com","name":"Jordan","absent":false}]`
	page := `{"status":"success","data":[` + strings.Join([]string{
		listed("A", "accepted", jordan),
		listed("B", "cancelled", jordan+`,"rescheduledToUid":"C"`),
		listed("C", "accepted", `,"rescheduledFromUid":"B","attendees":[{"email":"jordan@example.com","name":"Jordan","absent":true}]`),
		listed("D", "cancelled", jordan+`,"cancelledByEmail":"host@example.com"`),
		listed("E", "pending", jordan),
		// Someone else hosts F, which the account's user attends.
		strings.Replace(listed("F", "accepted", `,"attendees":[{"email":"host@example.com","name":"Host"}]`), account, "another-host", 1),
		listed("G", "accepted", `,"attendees":[{"email":"a@example.com","seatUid":"s1","createdAt":"2026-12-19T10:00:00.000Z"},{"email":"b@example.com","seatUid":"s2","confirmationStatus":"accepted"},`+
			`{"email":"c@example.com","seatUid":"s3","confirmationStatus":"pending"},{"email":"d@example.com","seatUid":"s4","confirmationStatus":"rejected"}]`),
	}, ",") + `],"pagination":{"nextCursor":"NEXT","hasMore":true}}`
	for _, kind := range []string{"embedded", "remote"} {
		s := newService()
		s.replies["GET /v2/bookings"] = []reply{{200, page}, {200, empty}}
		reader := s.executors(t)[kind]
		first, err := reader.ReadImportPage(t.Context(), importRequest(nil, "2026-12-27T00:00:00Z"))
		if err != nil || first.GetIssue().GetKind() != 0 || first.GetComplete() || string(first.GetCheckpoint()) != "NEXT" {
			t.Fatalf("%s: %v %v", kind, first, err)
		}
		var got []string
		for _, operation := range first.GetOperations() {
			got = append(got, operation.GetEvent().GetMessageId())
		}
		// C's no-show is of a meeting after the bound.
		want := []string{"calcom-A-booked", "calcom-B-booked", "calcom-C-booked", "calcom-D-booked", "calcom-G-booked-s1", "calcom-G-booked-s2"}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v", kind, got)
		}
		if action := first.GetOperations()[2].GetEvent().GetTrack().GetAction(); action != "Meeting Rescheduled" {
			t.Errorf("%s: %s", kind, action)
		}
		last, err := reader.ReadImportPage(t.Context(), importRequest(first.GetCheckpoint(), ""))
		if err != nil || !last.GetComplete() || !strings.Contains(s.queries["GET /v2/bookings"][1], "cursor=NEXT") ||
			s.versions["GET /v2/bookings"] != "2026-05-01" {
			t.Errorf("%s: %v %v %v", kind, last, err, s.queries)
		}
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(calcom.New(&http.Client{Transport: newService()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, calcom.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if got := check(t, executor, example.Account); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || got.GetAccountId() != account {
			t.Errorf("response %v", got)
		}
	})
}

// delivered is a webhook delivery of two attendees of a slot, jordan the booker.
func delivered(trigger, extra string) []byte {
	return []byte(`{"triggerEvent":"` + trigger + `","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1",` +
		`"startTime":"2026-12-28T15:00:00Z","organizer":{"email":"host@example.com"},` +
		`"attendees":[{"email":"sam@example.com","name":"Sam"},{"email":"jordan@example.com","name":"Jordan"}],` +
		`"responses":{"email":{"value":"jordan@example.com"}}` + extra + `}}`)
}

// tracked are "message id email" of each event of the delivery.
func tracked(response *v1.VerifyCallbackResponse) []string {
	var got []string
	for _, operation := range response.GetBusinessEvents().GetOperations() {
		if operation.GetTrack() != nil {
			got = append(got, operation.GetMessageId()+" "+operation.GetEmail())
		}
	}
	return got
}

func TestSeats(t *testing.T) {
	for kind, executor := range newService().executors(t) {
		for name, one := range map[string]struct {
			body []byte
			want []string
		}{
			"seat moved to an occupied slot": {
				delivered("BOOKING_RESCHEDULED", `,"seatsPerTimeSlot":5,"attendeeSeatId":"seat-j","rescheduleUid":"UID0"`),
				[]string{"calcom-UID1-booked-seat-j jordan@example.com"},
			},
			"seat moved to an empty slot": {
				delivered("BOOKING_RESCHEDULED", `,"seatsPerTimeSlot":5,"attendeeSeatId":"seat-j","rescheduleUid":"UID0"`),
				[]string{"calcom-UID1-booked-seat-j jordan@example.com"},
			},
			"two bookings merged by the host": {
				delivered("BOOKING_RESCHEDULED", `,"seatsPerTimeSlot":5,"rescheduleUid":"UID0"`), nil,
			},
			"seated booking moved by the host": {
				delivered("BOOKING_RESCHEDULED", `,"seatsPerTimeSlot":5,"rescheduleUid":"UID1"`),
				[]string{
					"calcom-UID1-moved-1798470000-1797760800000-0 sam@example.com",
					"calcom-UID1-moved-1798470000-1797760800000-1 jordan@example.com",
				},
			},
		} {
			if got := tracked(verify(t, executor, signed(one.body, secret))); !slices.Equal(got, one.want) {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
		// Each move is its own occurrence, the same on a retry.
		move := func(start string) string {
			body := strings.Replace(string(delivered("BOOKING_RESCHEDULED", `,"rescheduleUid":"UID1"`)), "2026-12-28T15", start, 1)
			return verify(t, executor, signed([]byte(body), secret)).GetBusinessEvents().GetDeliveryId()
		}
		if first := move("2026-12-29T15"); first != move("2026-12-29T15") || first == move("2026-12-30T15") {
			t.Errorf("%s: moves %s", kind, first)
		}
	}
}

// A rescheduling that waits for confirmation arrives as a booking made.
func TestConfirmedRescheduling(t *testing.T) {
	for kind, executor := range newService().executors(t) {
		body := []byte(strings.Replace(string(fixture(t, "rescheduled")), "BOOKING_RESCHEDULED", "BOOKING_CREATED", 1))
		if got := tracked(verify(t, executor, signed(body, secret))); !slices.Equal(got, []string{"calcom-UID2-booked jordan@example.com"}) {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestRescheduleRequest(t *testing.T) {
	extra := `,"requestReschedule":true,"cancelledBy":"host@example.com"`
	s := newService()
	s.replies["GET /v2/bookings/UID1"] = []reply{{200, `{"status":"success","data":{"uid":"UID1","status":"cancelled",` +
		`"start":"2026-12-28T15:00:00.000Z","eventType":{"id":42},"attendees":[` +
		`{"email":"sam@example.com","seatUid":"seat-s"},{"email":"jordan@example.com","seatUid":"seat-j"}]}}`}}
	for kind, executor := range s.executors(t) {
		references := verify(t, executor, signed(delivered("BOOKING_CANCELLED", extra), secret)).GetBusinessEvents().GetNotificationReferences()
		if len(references) != 2 || strings.Contains(references[0].GetDeliveryId()+references[1].GetDeliveryId(), "@") {
			t.Fatalf("%s: %v", kind, references)
		}
		for i, want := range []string{"calcom-UID1-canceled-seat-s", "calcom-UID1-canceled-seat-j"} {
			items := resolve(t, executor, references[i]).GetOperations().GetItems()
			if len(items) != 2 || items[1].GetMessageId() != want || items[1].GetTrack().GetAction() != "Meeting Canceled" ||
				items[1].GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-12-20T10:00:00Z" {
				t.Errorf("%s: %v", kind, items)
			}
		}
	}
}

func TestNoShowNotReported(t *testing.T) {
	for name, one := range map[string]struct{ email, attendees string }{
		"guest": {
			"guest@example.com",
			`[{"email":"jordan@example.com"},{"email":"guest@example.com","absent":true}]`,
		},
		"undone": {"jordan@example.com", `[{"email":"jordan@example.com","absent":false}]`},
	} {
		s := newService()
		s.replies["GET /v2/bookings/UID1"] = []reply{{200, `{"status":"success","data":{"uid":"UID1","status":"accepted",` +
			`"start":"2026-12-28T15:00:00.000Z","bookingFieldsResponses":{"email":"jordan@example.com"},"attendees":` + one.attendees + `}}`}}
		for kind, executor := range s.executors(t) {
			body := []byte(strings.Replace(string(fixture(t, "no_show")), "jordan@example.com\",\n        \"noShow", one.email+"\",\n        \"noShow", 1))
			references := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetNotificationReferences()
			if len(references) != 1 || references[0].GetPerson().GetEmail() != one.email {
				t.Fatalf("%s %s: %v", kind, name, references)
			}
			items := resolve(t, executor, references[0]).GetOperations().GetItems()
			if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
				t.Errorf("%s %s: %v", kind, name, items)
			}
		}
	}
}

func TestSeatAccepted(t *testing.T) {
	for kind, executor := range newService().executors(t) {
		body := []byte(`{"triggerEvent":"BOOKING_SEAT_ACCEPTED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1",` +
			`"seatsPerTimeSlot":5,"attendeeSeatId":"seat-j","attendees":[{"email":"jordan@example.com"}]}}`)
		response := verify(t, executor, signed(body, secret))
		if got := tracked(response); !slices.Equal(got, []string{"calcom-UID1-booked-seat-j jordan@example.com"}) ||
			response.GetBusinessEvents().GetOperations()[1].GetTrack().GetAction() != "Meeting Booked" {
			t.Errorf("%s: %v", kind, response)
		}
	}
}

// The first seat a host confirms comes without its seat's uid, which the booking holds.
func TestFirstConfirmedSeat(t *testing.T) {
	s := newService()
	s.replies["GET /v2/bookings/UID1"] = []reply{{200, `{"status":"success","data":{"uid":"UID1","status":"accepted",` +
		`"start":"2026-12-28T15:00:00.000Z","eventType":{"id":42},"attendees":[` +
		`{"email":"sam@example.com","seatUid":"seat-s","confirmationStatus":"pending"},` +
		`{"email":"jordan@example.com","seatUid":"seat-j","confirmationStatus":"accepted"}]}}`}}
	for kind, executor := range s.executors(t) {
		references := verify(t, executor, signed(delivered("BOOKING_CREATED", `,"seatsPerTimeSlot":5`), secret)).GetBusinessEvents().GetNotificationReferences()
		if len(references) != 2 {
			t.Fatalf("%s: %v", kind, references)
		}
		if items := resolve(t, executor, references[0]).GetOperations().GetItems(); len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
			t.Errorf("%s pending: %v", kind, items)
		}
		items := resolve(t, executor, references[1]).GetOperations().GetItems()
		if len(items) != 2 || items[1].GetMessageId() != "calcom-UID1-booked-seat-j" || items[1].GetTrack().GetAction() != "Meeting Booked" ||
			items[1].GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-12-20T10:00:00Z" {
			t.Errorf("%s: %v", kind, items)
		}
	}
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	s := newService()
	for kind, executor := range s.executors(t) {
		s.replies["GET /v2/bookings"] = []reply{{200, `{"status":"success","pagination":{"nextCursor":null,"hasMore":false}}`}}
		missing, err := executor.ReadImportPage(t.Context(), importRequest(nil, ""))
		if err != nil || missing.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || missing.GetComplete() {
			t.Errorf("%s: a missing list: %v %v", kind, missing, err)
		}
		s.replies["GET /v2/bookings"] = []reply{{200, empty}}
		if got, err := executor.ReadImportPage(t.Context(), importRequest(nil, "")); err != nil || got.GetIssue() != nil || !got.GetComplete() {
			t.Errorf("%s: an empty list: %v %v", kind, got, err)
		}
	}
}
