package calcom_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/calcom"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// merged is an object with the fields of every part, the later over the earlier.
func merged(parts ...object) object {
	whole := object{}
	for _, part := range parts {
		maps.Copy(whole, part)
	}
	return whole
}

// answered is the API's answer that holds data.
func answered(data any) string { return jsontest.Of(object{"status": "success", "data": data}) }

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex    sync.Mutex
	replies  map[string][]reply
	sent     []string
	queries  map[string][]url.Values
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
		s.queries, s.versions, s.bodies = map[string][]url.Values{}, map[string]string{}, map[string]string{}
	}
	s.queries[call] = append(s.queries[call], req.URL.Query())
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
	require.NoError(t, registry.Register(calcom.New(&http.Client{Transport: s})))
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func signed(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "X-Cal-Signature-256", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}}},
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	return string(body)
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return response
}

// properties are those of an event about the samples' meeting, with the fields of extra.
func properties(extra object) string {
	return jsontest.Of(merged(object{
		"startTime": "2026-12-28T15:00:00Z", "endTime": "2026-12-28T15:30:00Z", "eventTypeId": "42", "eventTypeName": "Intro call",
	}, extra))
}

func TestDeliveries(t *testing.T) {
	for name, want := range map[string]struct{ action, id, properties string }{
		"booked":      {"Meeting Booked", "calcom-UID1-booked", properties(nil)},
		"rescheduled": {"Meeting Rescheduled", "calcom-UID2-booked", properties(nil)},
		"canceled":    {"Meeting Canceled", "calcom-UID1-canceled", properties(object{"canceledBy": "host"})},
		"seated":      {"Meeting Booked", "calcom-UID1-booked-seat-jordan", properties(nil)},
	} {
		for kind, executor := range newService().executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				response := verify(t, executor, signed(fixture(t, name), secret))
				events := response.GetBusinessEvents()
				operations := events.GetOperations()
				require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				// The guest the booker named has no event.
				require.Len(t, operations, 2)
				track := operations[1]
				assert.Equal(t, want.id, track.GetMessageId())
				assert.Equal(t, want.id, events.GetDeliveryId())
				assert.Equal(t, "jordan@example.com", track.GetEmail())
				assert.Empty(t, track.GetUserId())
				assert.Equal(t, want.action, track.GetTrack().GetAction())
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), want.properties)
				assert.Equal(t, "2026-12-20T10:00:00Z", track.GetOccurredAt().AsTime().Format(time.RFC3339))
				again := verify(t, executor, signed(fixture(t, name), secret))
				assert.Equal(t, want.id, again.GetBusinessEvents().GetDeliveryId())
			})
		}
	}
}

func TestRefusedDeliveries(t *testing.T) {
	body := fixture(t, "booked")
	unsigned := signed(body, secret)
	unsigned.Headers[0].Values = [][]byte{[]byte("no-secret-provided")}
	altered := signed(body, secret)
	altered.Body = []byte(strings.Replace(body, "jordan@", "mallory@", 1))
	for kind, executor := range newService().executors(t) {
		for name, want := range map[string]struct {
			request *v1.VerifyCallbackRequest
			outcome v1.CallbackOutcome
		}{
			"forged":   {signed(body, "another-webhook-secret"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"unsigned": {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"altered":  {altered, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another event": {
				signed(`{"triggerEvent":"PING","createdAt":"2026-12-20T10:00:00Z","payload":{}}`, secret),
				v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
			},
			"not JSON": {signed(`not JSON`, secret), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"no booking": {
				signed(`{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{}}`, secret),
				v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
			},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				assert.Equal(t, want.outcome, verify(t, executor, want.request).GetOutcome())
			})
		}
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		for kind, executor := range newService().executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				// Anyone can sign with an empty key.
				req := signed(fixture(t, "booked"), "")
				req.Settings = settings
				reply := verify(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		}
	}
}

func TestABookingByPhone(t *testing.T) {
	const phone = `{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1","attendees":[{"email":"15550100@sms.cal.com","phoneNumber":"+15550100","name":"Jordan"}]}}`
	for kind, executor := range newService().executors(t) {
		t.Run(kind, func(t *testing.T) {
			operations := verify(t, executor, signed(phone, secret)).GetBusinessEvents().GetOperations()
			require.Len(t, operations, 2)
			assert.Empty(t, operations[1].GetEmail())
			assert.Equal(t, "+15550100", operations[1].GetPhone())
		})
	}
}

func TestIgnoredDeliveries(t *testing.T) {
	for name, body := range map[string]string{
		"nobody":   `{"triggerEvent":"BOOKING_CREATED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1","attendees":[]}}`,
		"unmarked": jsontest.Edit(t, fixture(t, "no_show"), jsontest.Replace("/payload/attendees/0/noShow", false)),
		"two seated bookings merged by the host": delivered("BOOKING_RESCHEDULED", object{
			"seatsPerTimeSlot": 5, "rescheduleUid": "UID0",
		}),
	} {
		for kind, executor := range newService().executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				operations := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetOperations()
				require.Len(t, operations, 1)
				assert.NotEmpty(t, operations[0].GetIgnore().GetReason())
			})
		}
	}
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	require.NoError(t, err)
	return response
}

func TestNoShow(t *testing.T) {
	gone := &v1.NotificationReference{Kind: "no-show", Id: "GONE", DeliveryId: "d", Facts: []byte(`{"e":"jordan@example.com"}`)}
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService()
			executor := s.executors(t)[kind]
			references := verify(t, executor, signed(fixture(t, "no_show"), secret)).GetBusinessEvents().GetNotificationReferences()
			require.Len(t, references, 1)
			assert.Equal(t, "jordan@example.com", references[0].GetPerson().GetEmail())
			assert.Equal(t, "UID1", references[0].GetId())
			assert.NotEmpty(t, references[0].GetDeliveryId())
			assert.NotContains(t, references[0].GetDeliveryId(), "jordan")
			operations := resolve(t, executor, references[0]).GetOperations().GetItems()
			require.Len(t, operations, 2)
			track := operations[1]
			assert.Equal(t, "Meeting No-Show", track.GetTrack().GetAction())
			assert.Equal(t, "calcom-UID1-noshow", track.GetMessageId())
			assert.Equal(t, "2026-12-28T15:00:00Z", track.GetOccurredAt().AsTime().Format(time.RFC3339))
			jsontest.Same(t, track.GetTrack().GetPropertiesJson(), properties(nil))
			assert.Equal(t, "2026-02-25", s.versions["GET /v2/bookings/UID1"])
			assert.Equal(t, "2026-06-12", s.versions["GET /v2/event-types/42"])
			assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, resolve(t, executor, gone).GetIgnored())
		})
	}
}

func check(t *testing.T, executor integrations.Executor, held map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(),
		&v1.CheckConnectionRequest{Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Access: integrations.ByCredentials(held)}})
	require.NoError(t, err)
	return response
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte, before string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "bookings", SyncMode: "backfill",
		Checkpoint: checkpoint, Window: &v1.ImportReadWindow{OccurredBefore: before},
	})
	require.NoError(t, err)
	return page
}

func TestARefusedRequest(t *testing.T) {
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService()
			s.replies["GET /v2/me"] = []reply{{404, `jordan@example.com`}}
			executor := s.executors(t)[kind]
			got := check(t, executor, credentials)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, got.GetIssue().GetKind())
			assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, got.GetAccess())
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, read(t, executor, nil, "").GetIssue().GetKind())
			assert.Equal(t, []string{"GET /v2/me", "GET /v2/me"}, s.sent)
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: calcom.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "bookings", Url: address, Active: active,
		VerificationSettings: map[string]string{"webhookSecret": secret},
	})
	require.NoError(t, err)
	return response
}

func TestSubscription(t *testing.T) {
	ours := object{"id": "hook-1", "subscriberUrl": address}
	hooks := answered(list{ours, object{"id": 7, "subscriberUrl": "https://other.example.com/"}})
	written := jsontest.Of(object{
		"active": true, "subscriberUrl": address, "secret": secret, "version": "2021-10-20",
		"triggers": list{"BOOKING_CREATED", "BOOKING_SEAT_ACCEPTED", "BOOKING_RESCHEDULED", "BOOKING_CANCELLED", "BOOKING_NO_SHOW_UPDATED"},
	})
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind+"/created", func(t *testing.T) {
			s := newService()
			got := subscribe(t, s.executors(t)[kind], true)
			assert.Nil(t, got.GetIssue())
			assert.Empty(t, got.GetVerificationSettings())
			jsontest.Same(t, []byte(s.bodies["POST /v2/webhooks"]), written)
		})
		// A webhook made with fewer triggers gets them all.
		t.Run(kind+"/kept", func(t *testing.T) {
			s := newService()
			s.replies["GET /v2/webhooks"] = []reply{{200, hooks}}
			s.replies["PATCH /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
			got := subscribe(t, s.executors(t)[kind], true)
			assert.Nil(t, got.GetIssue())
			assert.Empty(t, got.GetVerificationSettings())
			assert.Equal(t, []string{"GET /v2/webhooks", "PATCH /v2/webhooks/hook-1"}, s.sent)
			jsontest.Same(t, []byte(s.bodies["PATCH /v2/webhooks/hook-1"]), written)
		})
		t.Run(kind+"/removed", func(t *testing.T) {
			s := newService()
			s.replies["GET /v2/webhooks"] = []reply{{200, hooks}}
			s.replies["DELETE /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
			assert.Nil(t, subscribe(t, s.executors(t)[kind], false).GetIssue())
			assert.Equal(t, []string{"GET /v2/webhooks", "DELETE /v2/webhooks/hook-1"}, s.sent)
		})
		t.Run(kind+"/taken", func(t *testing.T) {
			s := newService()
			s.replies["POST /v2/webhooks"] = []reply{{409, ``}}
			got := subscribe(t, s.executors(t)[kind], true)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, got.GetIssue().GetKind())
		})
		t.Run(kind+"/refused", func(t *testing.T) {
			s := newService()
			s.replies["POST /v2/webhooks"] = []reply{{429, ``}}
			got := subscribe(t, s.executors(t)[kind], true)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, got.GetIssue().GetKind())
			assert.Empty(t, got.GetVerificationSettings())
		})
		// The pages shift when a webhook is made between two reads, so ours may come on both.
		t.Run(kind+"/listed twice", func(t *testing.T) {
			full := lo.Times(249, func(i int) any { return object{"id": i + 1, "subscriberUrl": "https://other.example.com/"} })
			s := newService()
			s.replies["GET /v2/webhooks"] = []reply{{200, answered(append(full, ours))}, {200, answered(list{ours})}}
			s.replies["PATCH /v2/webhooks/hook-1"] = []reply{{200, `{}`}}
			assert.Nil(t, subscribe(t, s.executors(t)[kind], true).GetIssue())
			assert.Equal(t, []string{"GET /v2/webhooks", "GET /v2/webhooks", "PATCH /v2/webhooks/hook-1"}, s.sent)
		})
	}
}

// listed is a booking of the import's list that the account's user hosts, with the fields of extra.
func listed(uid, status string, extra object) object {
	return merged(object{
		"uid": uid, "status": status, "start": "2026-12-28T15:00:00.000Z", "end": "2026-12-28T15:30:00.000Z",
		"createdAt": "2026-12-20T10:00:00.000Z", "updatedAt": "2026-12-21T09:00:00.000Z", "eventType": object{"id": 42, "slug": "intro"},
		"hosts": list{object{"uuid": account, "email": "host@example.com"}},
	}, extra)
}

func TestImport(t *testing.T) {
	jordan := object{"attendees": list{object{"email": "jordan@example.com", "name": "Jordan", "absent": false}}}
	page := jsontest.Of(object{
		"status": "success",
		"data": list{
			listed("A", "accepted", jordan),
			listed("B", "cancelled", merged(jordan, object{"rescheduledToUid": "C"})),
			listed("C", "accepted", object{
				"rescheduledFromUid": "B", "attendees": list{object{"email": "jordan@example.com", "name": "Jordan", "absent": true}},
			}),
			listed("D", "cancelled", merged(jordan, object{"cancelledByEmail": "host@example.com"})),
			listed("E", "pending", jordan),
			// Someone else hosts F, which the account's user attends.
			listed("F", "accepted", object{
				"hosts":     list{object{"uuid": "another-host", "email": "host@example.com"}},
				"attendees": list{object{"email": "host@example.com", "name": "Host"}},
			}),
			listed("G", "accepted", object{"attendees": list{
				object{"email": "a@example.com", "seatUid": "s1", "createdAt": "2026-12-19T10:00:00.000Z"},
				object{"email": "b@example.com", "seatUid": "s2", "confirmationStatus": "accepted"},
				object{"email": "c@example.com", "seatUid": "s3", "confirmationStatus": "pending"},
				object{"email": "d@example.com", "seatUid": "s4", "confirmationStatus": "rejected"},
			}}),
		},
		"pagination": object{"nextCursor": "NEXT", "hasMore": true},
	})
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService()
			s.replies["GET /v2/bookings"] = []reply{{200, page}, {200, empty}}
			executor := s.executors(t)[kind]
			first := read(t, executor, nil, "2026-12-27T00:00:00Z")
			require.Nil(t, first.GetIssue())
			assert.False(t, first.GetComplete())
			assert.Equal(t, "NEXT", string(first.GetCheckpoint()))
			got := lo.Map(first.GetOperations(), func(operation *v1.ImportOperation, _ int) string {
				return operation.GetEvent().GetMessageId()
			})
			// C's no-show is of a meeting after the bound.
			require.Equal(t, []string{
				"calcom-A-booked", "calcom-B-booked", "calcom-C-booked", "calcom-D-booked", "calcom-G-booked-s1", "calcom-G-booked-s2",
			}, got)
			assert.Equal(t, "Meeting Rescheduled", first.GetOperations()[2].GetEvent().GetTrack().GetAction())
			assert.True(t, read(t, executor, first.GetCheckpoint(), "").GetComplete())
			assert.Equal(t, []url.Values{{"limit": {"20"}}, {"limit": {"20"}, "cursor": {"NEXT"}}}, s.queries["GET /v2/bookings"])
			assert.Equal(t, "2026-05-01", s.versions["GET /v2/bookings"])
		})
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(calcom.New(&http.Client{Transport: newService()})))
	integrationstest.SettingsVersions(t, registry, calcom.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		got := check(t, executor, example.Account)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, got.GetAccess())
		assert.Equal(t, account, got.GetAccountId())
	})
}

// delivered is a webhook delivery of two attendees of a slot, jordan the booker, with the fields of extra in its
// payload.
func delivered(trigger string, extra object) string {
	return jsontest.Of(object{"triggerEvent": trigger, "createdAt": "2026-12-20T10:00:00Z", "payload": merged(object{
		"uid": "UID1", "startTime": "2026-12-28T15:00:00Z", "organizer": object{"email": "host@example.com"},
		"attendees": list{object{"email": "sam@example.com", "name": "Sam"}, object{"email": "jordan@example.com", "name": "Jordan"}},
		"responses": object{"email": object{"value": "jordan@example.com"}},
	}, extra)})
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
	moved := object{"seatsPerTimeSlot": 5, "attendeeSeatId": "seat-j", "rescheduleUid": "UID0"}
	for name, one := range map[string]struct {
		body string
		want []string
	}{
		"seat moved to an occupied slot": {
			delivered("BOOKING_RESCHEDULED", moved),
			[]string{"calcom-UID1-booked-seat-j jordan@example.com"},
		},
		"seat moved to an empty slot": {
			delivered("BOOKING_RESCHEDULED", merged(moved, object{
				"attendees": list{object{"email": "jordan@example.com", "name": "Jordan"}},
			})),
			[]string{"calcom-UID1-booked-seat-j jordan@example.com"},
		},
		"seated booking moved by the host": {
			delivered("BOOKING_RESCHEDULED", object{"seatsPerTimeSlot": 5, "rescheduleUid": "UID1"}),
			[]string{
				"calcom-UID1-moved-1798470000-1797760800000-0 sam@example.com",
				"calcom-UID1-moved-1798470000-1797760800000-1 jordan@example.com",
			},
		},
	} {
		for kind, executor := range newService().executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				assert.Equal(t, one.want, tracked(verify(t, executor, signed(one.body, secret))))
			})
		}
	}
}

// Each move is its own occurrence, the same on a retry.
func TestMoves(t *testing.T) {
	for kind, executor := range newService().executors(t) {
		t.Run(kind, func(t *testing.T) {
			move := func(start string) string {
				body := delivered("BOOKING_RESCHEDULED", object{"rescheduleUid": "UID1", "startTime": start})
				return verify(t, executor, signed(body, secret)).GetBusinessEvents().GetDeliveryId()
			}
			first := move("2026-12-29T15:00:00Z")
			assert.NotEmpty(t, first)
			assert.Equal(t, first, move("2026-12-29T15:00:00Z"))
			assert.NotEqual(t, first, move("2026-12-30T15:00:00Z"))
		})
	}
}

// A rescheduling that waits for confirmation arrives as a booking made.
func TestConfirmedRescheduling(t *testing.T) {
	body := jsontest.Edit(t, fixture(t, "rescheduled"), jsontest.Replace("/triggerEvent", "BOOKING_CREATED"))
	for kind, executor := range newService().executors(t) {
		t.Run(kind, func(t *testing.T) {
			assert.Equal(t, []string{"calcom-UID2-booked jordan@example.com"}, tracked(verify(t, executor, signed(body, secret))))
		})
	}
}

func TestRescheduleRequest(t *testing.T) {
	s := newService()
	s.replies["GET /v2/bookings/UID1"] = []reply{{200, answered(object{
		"uid": "UID1", "status": "cancelled", "start": "2026-12-28T15:00:00.000Z", "eventType": object{"id": 42},
		"attendees": list{object{"email": "sam@example.com", "seatUid": "seat-s"}, object{"email": "jordan@example.com", "seatUid": "seat-j"}},
	})}}
	body := delivered("BOOKING_CANCELLED", object{"requestReschedule": true, "cancelledBy": "host@example.com"})
	for kind, executor := range s.executors(t) {
		t.Run(kind, func(t *testing.T) {
			references := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetNotificationReferences()
			require.Len(t, references, 2)
			for i, want := range []string{"calcom-UID1-canceled-seat-s", "calcom-UID1-canceled-seat-j"} {
				assert.NotEmpty(t, references[i].GetDeliveryId())
				assert.NotContains(t, references[i].GetDeliveryId(), "@")
				items := resolve(t, executor, references[i]).GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, want, items[1].GetMessageId())
				assert.Equal(t, "Meeting Canceled", items[1].GetTrack().GetAction())
				assert.Equal(t, "2026-12-20T10:00:00Z", items[1].GetOccurredAt().AsTime().Format(time.RFC3339))
			}
		})
	}
}

func TestNoShowNotReported(t *testing.T) {
	for name, one := range map[string]struct {
		email     string
		attendees list
	}{
		"guest": {
			"guest@example.com",
			list{object{"email": "jordan@example.com"}, object{"email": "guest@example.com", "absent": true}},
		},
		"undone": {"jordan@example.com", list{object{"email": "jordan@example.com", "absent": false}}},
	} {
		s := newService()
		s.replies["GET /v2/bookings/UID1"] = []reply{{200, answered(object{
			"uid": "UID1", "status": "accepted", "start": "2026-12-28T15:00:00.000Z",
			"bookingFieldsResponses": object{"email": "jordan@example.com"}, "attendees": one.attendees,
		})}}
		body := jsontest.Edit(t, fixture(t, "no_show"), jsontest.Replace("/payload/attendees/0/email", one.email))
		for kind, executor := range s.executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				references := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetNotificationReferences()
				require.Len(t, references, 1)
				assert.Equal(t, one.email, references[0].GetPerson().GetEmail())
				items := resolve(t, executor, references[0]).GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.NotEmpty(t, items[0].GetIgnore().GetReason())
			})
		}
	}
}

func TestSeatAccepted(t *testing.T) {
	const body = `{"triggerEvent":"BOOKING_SEAT_ACCEPTED","createdAt":"2026-12-20T10:00:00Z","payload":{"uid":"UID1",
		"seatsPerTimeSlot":5,"attendeeSeatId":"seat-j","attendees":[{"email":"jordan@example.com"}]}}`
	for kind, executor := range newService().executors(t) {
		t.Run(kind, func(t *testing.T) {
			response := verify(t, executor, signed(body, secret))
			require.Equal(t, []string{"calcom-UID1-booked-seat-j jordan@example.com"}, tracked(response))
			require.Len(t, response.GetBusinessEvents().GetOperations(), 2)
			assert.Equal(t, "Meeting Booked", response.GetBusinessEvents().GetOperations()[1].GetTrack().GetAction())
		})
	}
}

// The first seat a host confirms comes without its seat's uid, which the booking holds.
func TestFirstConfirmedSeat(t *testing.T) {
	s := newService()
	s.replies["GET /v2/bookings/UID1"] = []reply{{200, answered(object{
		"uid": "UID1", "status": "accepted", "start": "2026-12-28T15:00:00.000Z", "eventType": object{"id": 42},
		"attendees": list{
			object{"email": "sam@example.com", "seatUid": "seat-s", "confirmationStatus": "pending"},
			object{"email": "jordan@example.com", "seatUid": "seat-j", "confirmationStatus": "accepted"},
		},
	})}}
	body := delivered("BOOKING_CREATED", object{"seatsPerTimeSlot": 5})
	for kind, executor := range s.executors(t) {
		t.Run(kind, func(t *testing.T) {
			references := verify(t, executor, signed(body, secret)).GetBusinessEvents().GetNotificationReferences()
			require.Len(t, references, 2)
			pending := resolve(t, executor, references[0]).GetOperations().GetItems()
			require.Len(t, pending, 1)
			assert.NotEmpty(t, pending[0].GetIgnore().GetReason())
			items := resolve(t, executor, references[1]).GetOperations().GetItems()
			require.Len(t, items, 2)
			assert.Equal(t, "calcom-UID1-booked-seat-j", items[1].GetMessageId())
			assert.Equal(t, "Meeting Booked", items[1].GetTrack().GetAction())
			assert.Equal(t, "2026-12-20T10:00:00Z", items[1].GetOccurredAt().AsTime().Format(time.RFC3339))
		})
	}
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	s := newService()
	for kind, executor := range s.executors(t) {
		t.Run(kind, func(t *testing.T) {
			s.replies["GET /v2/bookings"] = []reply{{200, `{"status":"success","pagination":{"nextCursor":null,"hasMore":false}}`}}
			missing := read(t, executor, nil, "")
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, missing.GetIssue().GetKind())
			assert.False(t, missing.GetComplete())
			s.replies["GET /v2/bookings"] = []reply{{200, empty}}
			none := read(t, executor, nil, "")
			assert.Nil(t, none.GetIssue())
			assert.True(t, none.GetComplete())
		})
	}
}
