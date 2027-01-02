package calendly_test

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
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/calendly"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	key      = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address  = "https://app.example.com/hooks/example"
	token    = "example-token"
	userURI  = "https://api.calendly.com/users/USER1"
	orgURI   = "https://api.calendly.com/organizations/ORG1"
	empty    = `{"collection":[],"pagination":{"count":0,"next_page":null}}`
	listHook = "GET /webhook_subscriptions"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

var (
	credentials = map[string]string{"accessToken": token}
	held        = map[string]string{"signingKey": key}
	me          = jsontest.Of(object{"resource": object{"uri": userURI, "current_organization": orgURI}})
	admin       = jsontest.Of(object{"collection": list{object{"role": "admin", "organization": orgURI}}})
	member      = jsontest.Of(object{"collection": list{object{"role": "user", "organization": orgURI}}})
)

// merged is an object with the fields of every part, the later over the earlier.
func merged(parts ...object) object {
	whole := object{}
	for _, part := range parts {
		maps.Copy(whole, part)
	}
	return whole
}

// listed is a page of a list, next the address of the one after it or nil.
func listed(next any, items ...object) string {
	return jsontest.Of(object{"collection": append([]object{}, items...), "pagination": object{"next_page": next}})
}

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex   sync.Mutex
	replies map[string][]reply
	sent    []string
	queries map[string][]url.Values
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
		s.queries, s.bodies = map[string][]url.Values{}, map[string]string{}
	}
	s.queries[call] = append(s.queries[call], req.URL.Query())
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

// changes are the calls that were no reading.
func (s *service) changes() []string {
	return slices.DeleteFunc(slices.Clone(s.sent), func(call string) bool { return strings.HasPrefix(call, "GET ") })
}

func (s *service) executors(t *testing.T) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(calendly.New(&http.Client{Transport: s})))
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	return string(body)
}

func signed(body, with string, at time.Time) *v1.VerifyCallbackRequest {
	stamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(with))
	_, _ = mac.Write([]byte(stamp + "." + body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: calendly.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingKey": key},
		Headers: []*v1.CallbackHeader{{Name: "Calendly-Webhook-Signature", Values: [][]byte{
			[]byte("t=" + stamp + ",v1=" + hex.EncodeToString(mac.Sum(nil))),
		}}},
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return response
}

func TestDeliveries(t *testing.T) {
	meeting := object{
		"startTime": "2026-12-28T15:00:00Z", "endTime": "2026-12-28T15:30:00Z", "eventTypeId": "TYPE1", "eventTypeName": "Intro call",
	}
	for name, want := range map[string]struct {
		action, id, at string
		properties     object
	}{
		"booked":      {"Meeting Booked", "calendly-INV1-booked", "2026-12-20T10:00:00Z", meeting},
		"rescheduled": {"Meeting Rescheduled", "calendly-INV2-rescheduled", "2026-12-20T10:00:00Z", meeting},
		"canceled":    {"Meeting Canceled", "calendly-INV1-canceled", "2026-12-21T09:00:00Z", merged(meeting, object{"canceledBy": "invitee"})},
		"no_show":     {"Meeting No-Show", "calendly-INV1-noshow-NS1", "2026-12-28T16:00:00Z", meeting},
	} {
		for kind, executor := range newService(admin).executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				body := fixture(t, name)
				response := verify(t, executor, signed(body, key, time.Now()))
				events := response.GetBusinessEvents()
				operations := events.GetOperations()
				require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
				require.Len(t, operations, 2)
				assert.Equal(t, want.id, events.GetDeliveryId())
				jsontest.Same(t, operations[0].GetIdentify().GetTraitsJson(), `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}`)
				track := operations[1]
				assert.Equal(t, want.action, track.GetTrack().GetAction())
				assert.Equal(t, want.id, track.GetMessageId())
				assert.Empty(t, track.GetUserId())
				assert.Equal(t, want.at, track.GetOccurredAt().AsTime().Format(time.RFC3339))
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(want.properties))
				// A retry signed later gives the same ids.
				again := verify(t, executor, signed(body, key, time.Now().Add(-time.Minute)))
				assert.Equal(t, want.id, again.GetBusinessEvents().GetDeliveryId())
			})
		}
	}
}

func TestRefusedDeliveries(t *testing.T) {
	body, now := fixture(t, "booked"), time.Now()
	for kind, executor := range newService(admin).executors(t) {
		for name, want := range map[string]struct {
			request *v1.VerifyCallbackRequest
			outcome v1.CallbackOutcome
		}{
			"forged":        {signed(body, "another-signing-key", now), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"stale":         {signed(body, key, now.Add(-time.Hour)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"future":        {signed(body, key, now.Add(time.Hour)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another event": {signed(`{"event":"invitee_no_show.deleted","payload":{}}`, key, now), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"not JSON":      {signed(`not JSON`, key, now), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				assert.Equal(t, want.outcome, verify(t, executor, want.request).GetOutcome())
			})
		}
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingKey": ""}} {
		for kind, executor := range newService(admin).executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				// Anyone can sign with an empty key.
				req := signed(fixture(t, "booked"), "", time.Now())
				req.Settings = settings
				reply := verify(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		}
	}
}

func TestIgnoredDeliveries(t *testing.T) {
	for name, body := range map[string]string{
		"canceled for a rescheduling": fixture(t, "canceled_for_reschedule"),
		"no email":                    jsontest.Edit(t, fixture(t, "booked"), jsontest.Replace("/payload/email", "")),
	} {
		for kind, executor := range newService(admin).executors(t) {
			t.Run(kind+"/"+name, func(t *testing.T) {
				operations := verify(t, executor, signed(body, key, time.Now())).GetBusinessEvents().GetOperations()
				require.Len(t, operations, 1)
				assert.NotEmpty(t, operations[0].GetIgnore().GetReason())
			})
		}
	}
}

// check names no account when it is a new one.
func check(t *testing.T, executor integrations.Executor, account string, held map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: calendly.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(held)},
	})
	require.NoError(t, err)
	return response
}

func TestCheckConnection(t *testing.T) {
	for _, want := range []struct {
		role, account string
		query         url.Values
	}{
		{admin, "ORG1", url.Values{"count": {"1"}, "organization": {orgURI}}},
		{member, "USER1", url.Values{"count": {"1"}, "user": {userURI}}},
	} {
		for _, kind := range []string{"embedded", "remote"} {
			t.Run(kind+"/"+want.account, func(t *testing.T) {
				s := newService(want.role)
				got := check(t, s.executors(t)[kind], "", credentials)
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, got.GetAccess())
				assert.Equal(t, want.account, got.GetAccountId())
				require.Len(t, got.GetSubscriptionTopics(), 1)
				assert.Nil(t, got.GetSubscriptionTopics()[0].GetIssue())
				require.Len(t, got.GetImportStreams(), 1)
				assert.Nil(t, got.GetImportStreams()[0].GetIssue())
				assert.Equal(t, []url.Values{want.query}, s.queries["GET /scheduled_events"])
			})
		}
	}
}

func TestRefusals(t *testing.T) {
	for name, want := range map[string]struct {
		answer reply
		issue  v1.IssueKind
		access v1.CheckState
	}{
		"plan":      {reply{403, `{"message":"Please upgrade to a paid Calendly account."}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"not found": {reply{404, `{}`}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, v1.CheckState_CHECK_STATE_UNKNOWN},
	} {
		for _, kind := range []string{"embedded", "remote"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				s := newService(admin)
				s.replies["GET /users/me"] = []reply{want.answer}
				executor := s.executors(t)[kind]
				got := check(t, executor, "", credentials)
				assert.Equal(t, want.issue, got.GetIssue().GetKind())
				assert.Equal(t, want.access, got.GetAccess())
				assert.Equal(t, want.issue, read(t, executor, "ORG1", nil, "").GetIssue().GetKind())
				assert.Equal(t, []string{"GET /users/me", "GET /users/me"}, s.sent)
			})
		}
	}
}

func subscribe(t *testing.T, executor integrations.Executor, account string, active bool, held map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: calendly.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "meetings", Url: address, Active: active,
		VerificationSettings: held,
	})
	require.NoError(t, err)
	return response
}

func hook(id, to, state string) object {
	return object{
		"uri": "https://api.calendly.com/webhook_subscriptions/" + id, "callback_url": to, "state": state,
		"events": list{"invitee.created", "invitee.canceled", "invitee_no_show.created"},
	}
}

// created is the request that makes the webhook of the organization, or of the member with the fields of extra.
func created(extra object) string {
	return jsontest.Of(merged(object{
		"url": address, "signing_key": key, "scope": "organization", "organization": orgURI,
		"events": list{"invitee.created", "invitee.canceled", "invitee_no_show.created"},
	}, extra))
}

var ofMember = object{"scope": "user", "user": userURI}

func TestSubscription(t *testing.T) {
	for _, kind := range []string{"embedded", "remote"} {
		// The webhooks of the scope are listed once, or the organization's and then the member's.
		run := func(t *testing.T, role, account string, active bool, hooks ...string) (*service, *v1.TopicSubscriptionResponse) {
			t.Helper()
			s := newService(role)
			s.replies[listHook] = nil
			for _, page := range hooks {
				s.replies[listHook] = append(s.replies[listHook], reply{200, page})
			}
			s.replies["DELETE /webhook_subscriptions/HOOK1"] = []reply{{204, ``}}
			return s, subscribe(t, s.executors(t)[kind], account, active, held)
		}
		t.Run(kind+"/created", func(t *testing.T) {
			s, got := run(t, admin, "ORG1", true, empty)
			assert.Nil(t, got.GetIssue())
			assert.Empty(t, got.GetVerificationSettings())
			jsontest.Same(t, []byte(s.bodies["POST /webhook_subscriptions"]), created(nil))
		})
		t.Run(kind+"/member", func(t *testing.T) {
			s, got := run(t, member, "USER1", true, empty)
			assert.Nil(t, got.GetIssue())
			jsontest.Same(t, []byte(s.bodies["POST /webhook_subscriptions"]), created(ofMember))
			assert.Equal(t, []url.Values{
				{"count": {"100"}, "organization": {orgURI}, "scope": {"user"}, "user": {userURI}},
			}, s.queries[listHook])
		})
		t.Run(kind+"/kept", func(t *testing.T) {
			s, got := run(t, admin, "ORG1", true, listed(nil, hook("HOOK1", address, "active")))
			assert.Nil(t, got.GetIssue())
			assert.Empty(t, got.GetVerificationSettings())
			assert.Empty(t, s.changes())
		})
		// A webhook Calendly disabled is replaced.
		t.Run(kind+"/disabled", func(t *testing.T) {
			s, got := run(t, admin, "ORG1", true, listed(nil, hook("HOOK1", address, "disabled")))
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, []string{"DELETE /webhook_subscriptions/HOOK1", "POST /webhook_subscriptions"}, s.changes())
		})
		// The organization's list holds the webhook, the member's none.
		t.Run(kind+"/removed", func(t *testing.T) {
			s, got := run(t, admin, "ORG1", false,
				listed(nil, hook("HOOK1", address, "active"), hook("HOOK2", "https://other.example.com/", "active")), empty)
			assert.Nil(t, got.GetIssue())
			assert.Equal(t, []string{"DELETE /webhook_subscriptions/HOOK1"}, s.changes())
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
			t.Run(kind+"/"+name, func(t *testing.T) {
				got := subscribe(t, executor, "ORG1", true, held)
				assert.Equal(t, want.issue, got.GetIssue().GetKind())
				assert.Empty(t, got.GetVerificationSettings())
			})
		}
	}
}

func read(t *testing.T, executor integrations.Executor, account string, checkpoint []byte, before string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: calendly.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "meetings", SyncMode: "backfill",
		Checkpoint: checkpoint, Window: &v1.ImportReadWindow{OccurredBefore: before},
	})
	require.NoError(t, err)
	return page
}

// person is an invitee of the import's list, with the fields of extra.
func person(id string, extra object) object {
	return merged(object{
		"uri": "https://api.calendly.com/scheduled_events/EVENT1/invitees/" + id, "email": "jordan@example.com", "name": "Jordan",
		"created_at": "2026-12-20T10:00:00Z",
	}, extra)
}

func TestImport(t *testing.T) {
	event := func(id string) object {
		return object{
			"uri": "https://api.calendly.com/scheduled_events/" + id, "name": "Intro call", "event_type": "https://api.calendly.com/event_types/TYPE1",
			"start_time": "2026-12-28T15:00:00Z", "end_time": "2026-12-28T15:30:00Z",
		}
	}
	canceled := object{"cancellation": object{"canceler_type": "host", "reason": "private", "created_at": "2026-12-21T09:00:00Z"}}
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService(admin)
			s.replies["GET /scheduled_events"] = []reply{
				{200, listed("https://api.calendly.com/scheduled_events?page_token=NEXT", event("EVENT1"))},
				{200, listed(nil, event("EVENT2"))},
			}
			s.replies["GET /scheduled_events/EVENT1/invitees"] = []reply{{200, listed(nil,
				person("A", nil),
				person("B", merged(canceled, object{"rescheduled": true})),
				person("C", canceled),
				person("D", object{
					"old_invitee": "https://api.calendly.com/scheduled_events/EVENT0/invitees/B",
					"no_show":     object{"uri": "https://api.calendly.com/invitee_no_shows/NS1", "created_at": "2026-12-28T16:00:00Z"},
				}),
				object{"uri": "https://api.calendly.com/scheduled_events/EVENT1/invitees/E", "created_at": "2026-12-20T10:00:00Z"},
			)}}
			s.replies["GET /scheduled_events/EVENT2/invitees"] = []reply{{200, listed(nil, person("F", nil))}}
			executor := s.executors(t)[kind]
			var ids []string
			var checkpoint []byte
			for pages := 1; ; pages++ {
				require.LessOrEqual(t, pages, 3, "the import does not end")
				page := read(t, executor, "ORG1", checkpoint, "2026-12-27T00:00:00Z")
				require.Nil(t, page.GetIssue())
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
			assert.Equal(t, []string{
				"calendly-A-booked", "calendly-B-booked", "calendly-C-booked", "calendly-C-canceled", "calendly-D-rescheduled",
				"skipped E", "calendly-F-booked",
			}, ids)
			assert.Equal(t, []url.Values{
				{"count": {"10"}, "organization": {orgURI}, "sort": {"start_time:asc"}},
				{"count": {"10"}, "organization": {orgURI}, "sort": {"start_time:asc"}, "page_token": {"NEXT"}},
			}, s.queries["GET /scheduled_events"])
		})
	}
}

// A group meeting with more invitees than one answer holds goes on from the invitee page it stopped at.
func TestImportLargeMeeting(t *testing.T) {
	people := func(prefix string, next any) reply {
		var all []object
		for i := range 100 {
			all = append(all, person(prefix+strconv.Itoa(i), object{
				"cancellation": object{"canceler_type": "host", "created_at": "2026-12-21T09:00:00Z"},
			}))
		}
		return reply{200, listed(next, all...)}
	}
	for _, kind := range []string{"embedded", "remote"} {
		t.Run(kind, func(t *testing.T) {
			s := newService(admin)
			s.replies["GET /scheduled_events"] = []reply{{200, listed(nil, object{"uri": "https://api.calendly.com/scheduled_events/EVENT1"})}}
			s.replies["GET /scheduled_events/EVENT1/invitees"] = []reply{
				people("A", "https://api.calendly.com/x?page_token=MORE"), people("B", nil),
			}
			executor := s.executors(t)[kind]
			first := read(t, executor, "ORG1", nil, "")
			assert.False(t, first.GetComplete())
			require.Len(t, first.GetOperations(), 200)
			second := read(t, executor, "ORG1", first.GetCheckpoint(), "")
			assert.True(t, second.GetComplete())
			assert.Len(t, second.GetOperations(), 200)
			assert.Equal(t, []url.Values{
				{"count": {"100"}}, {"count": {"100"}, "page_token": {"MORE"}},
			}, s.queries["GET /scheduled_events/EVENT1/invitees"])
		})
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(calendly.New(&http.Client{Transport: newService(admin)})))
	integrationstest.SettingsVersions(t, registry, calendly.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, "", example.Account).GetAccess())
	})
}

// A token of another account neither imports nor answers for the webhooks.
func TestAnotherAccount(t *testing.T) {
	for name, role := range map[string]string{"admin": admin, "member": member} {
		for _, kind := range []string{"embedded", "remote"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				s := newService(role)
				executor := s.executors(t)[kind]
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, read(t, executor, "OTHER", nil, "").GetIssue().GetKind())
				for _, active := range []bool{true, false} {
					got := subscribe(t, executor, "OTHER", active, held)
					assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetIssue().GetKind(), "active %v", active)
				}
				assert.Equal(t, slices.Repeat([]string{"GET /users/me", "GET /organization_memberships"}, 3), s.sent)
			})
		}
	}
}

// An account keeps the scope it was bound with when the member's role changes.
func TestRoleChange(t *testing.T) {
	refusal := reply{403, `{"message":"You do not have permission"}`}
	ours := listed(nil, hook("HOOK1", address, "active"))
	for _, kind := range []string{"embedded", "remote"} {
		// Promoted: the member's account stays the member's.
		t.Run(kind+"/promoted", func(t *testing.T) {
			s := newService(admin)
			executor := s.executors(t)[kind]
			assert.Equal(t, "USER1", check(t, executor, "USER1", credentials).GetAccountId())
			assert.Nil(t, read(t, executor, "USER1", nil, "").GetIssue())
			assert.Equal(t, []url.Values{
				{"count": {"1"}, "user": {userURI}}, {"count": {"10"}, "sort": {"start_time:asc"}, "user": {userURI}},
			}, s.queries["GET /scheduled_events"])
		})
		t.Run(kind+"/promoted subscribes", func(t *testing.T) {
			s := newService(admin)
			assert.Nil(t, subscribe(t, s.executors(t)[kind], "USER1", true, held).GetIssue())
			jsontest.Same(t, []byte(s.bodies["POST /webhook_subscriptions"]), created(ofMember))
		})
		// A webhook of either scope is removed.
		for name, hooks := range map[string][]reply{
			"made as a member": {{200, empty}, {200, ours}},
			"made as an admin": {{200, ours}, {200, empty}},
		} {
			t.Run(kind+"/promoted removes one "+name, func(t *testing.T) {
				s := newService(admin)
				s.replies[listHook] = hooks
				s.replies["DELETE /webhook_subscriptions/HOOK1"] = []reply{{204, ``}}
				assert.Nil(t, subscribe(t, s.executors(t)[kind], "USER1", false, nil).GetIssue())
				assert.Equal(t, []string{"DELETE /webhook_subscriptions/HOOK1"}, s.changes())
			})
		}
		// Demoted: the organization's account is refused.
		t.Run(kind+"/demoted", func(t *testing.T) {
			s := newService(member)
			executor := s.executors(t)[kind]
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, check(t, executor, "ORG1", credentials).GetIssue().GetKind())
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, read(t, executor, "ORG1", nil, "").GetIssue().GetKind())
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, subscribe(t, executor, "ORG1", true, held).GetIssue().GetKind())
			assert.Empty(t, s.changes())
		})
		// The organization's webhook cannot be listed, so its removal does not answer success, and a member's removal
		// does not need the organization's.
		for account, want := range map[string]v1.IssueKind{
			"ORG1": v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, "USER1": v1.IssueKind_ISSUE_KIND_UNSPECIFIED,
		} {
			t.Run(kind+"/demoted removal from "+account, func(t *testing.T) {
				s := newService(member)
				s.replies[listHook] = []reply{refusal, {200, empty}}
				assert.Equal(t, want, subscribe(t, s.executors(t)[kind], account, false, nil).GetIssue().GetKind())
			})
		}
	}
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	s := newService(admin)
	for kind, executor := range s.executors(t) {
		t.Run(kind, func(t *testing.T) {
			s.replies["GET /scheduled_events"] = []reply{{200, `{"pagination":{"next_page":null}}`}}
			missing := read(t, executor, "ORG1", nil, "")
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, missing.GetIssue().GetKind())
			assert.False(t, missing.GetComplete())
			s.replies["GET /scheduled_events"] = []reply{{200, empty}}
			none := read(t, executor, "ORG1", nil, "")
			assert.Nil(t, none.GetIssue())
			assert.True(t, none.GetComplete())
		})
	}
}
