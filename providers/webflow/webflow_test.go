package webflow_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/webflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	token   = "wf-example-token"
	secret  = "private-webhook-secret"
	address = "https://app.example.com/hooks/example"
	site    = "65427cf400e02b306eaa049c"
)

var credentials = map[string]string{"siteToken": token}

// service answers "METHOD /path" and keeps the requests it was sent.
type service struct {
	answers map[string]string
	status  map[string]int
	refusal string
	mutex   sync.Mutex
	sent    []string
	queries map[string]url.Values
	bodies  map[string]string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.webflow.com" || req.Header.Get("Authorization") != "Bearer "+token {
		return nil, fmt.Errorf("unexpected host or token")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v2")
	s.sent = append(s.sent, call)
	s.queries[call] = req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = string(body)
	}
	status, answer := http.StatusNotFound, `{}`
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := s.status[call]; set != 0 {
		status, answer = set, jsontest.Of(object{"code": s.refusal, "message": "private-value"})
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusFound {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func open(answers map[string]string) *service {
	return &service{answers: answers, status: map[string]int{}, bodies: map[string]string{}, queries: map[string]url.Values{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(webflow.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

const (
	sitesCall = "GET /sites"
	formsCall = "GET /sites/" + site + "/forms"
	hooksCall = "GET /sites/" + site + "/webhooks"
	makeCall  = "POST /sites/" + site + "/webhooks"
)

var sites = jsontest.Of(object{"sites": list{object{"id": site}}})

// forms has the fields of one form as an object and of another as a list, as Webflow's pages show
// both.
const forms = `{"forms":[
	{"id":"65429eadebe8a9f3a30f62d0","formElementId":"4e038d2c-6a1e-4953-7be9-a59a2b453177","displayName":"Contact Us","fields":{
		"a":{"displayName":"email","type":"Email"},"b":{"displayName":"First Name","type":"Plain"},
		"c":{"displayName":"Friend","type":"Plain"},"d":{"displayName":"Phone Number","type":"Phone"},
		"e":{"displayName":"Seats","type":"Number"},"i":{"displayName":"Member number","type":"Number"},
		"j":{"displayName":"Door code","type":"Number"},"k":{"displayName":"PIN","type":"Number"},"f":{"displayName":"Code","type":"Plain"},"g":{"displayName":"Updates","type":"Plain"},
		"h":{"displayName":"Pin","type":"Password"}}},
	{"id":"75429eadebe8a9f3a30f62d0","displayName":"Second","fields":[{"a":{"displayName":"email","type":"Email"}}]}
],"pagination":{"limit":100,"offset":0,"total":2}}`

var data = object{
	"email": "laura@example.com", "First Name": "private-value", "Friend": "private-value", "Phone Number": 15550000000,
	"Seats": "3", "Member number": "1234567", "Door code": "4321", "PIN": true, "my diagnosis is private": "true", "Updates": "true", "Pin": "9999",
}

const properties = `{"answers":{"Seats":3,"Updates":true},"formId":"4e038d2c-6a1e-4953-7be9-a59a2b453177",
	"formTitle":"Contact Us","responseId":"6321ca84df3949bfc6752327"}`

func payload(data object) string {
	return jsontest.Of(object{"triggerType": "form_submission", "payload": object{
		"name": "Contact Us", "siteId": site, "data": data, "submittedAt": "2022-09-14T12:35:16.117Z",
		"id": "6321ca84df3949bfc6752327", "formId": "65429eadebe8a9f3a30f62d0", "formElementId": "4e038d2c-6a1e-4953-7be9-a59a2b453177",
	}})
}

func signedAt(body string, at time.Time) *v1.VerifyCallbackRequest {
	return signedWith(body, secret, at)
}

func signedWith(body, with string, at time.Time) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(with))
	mac.Write([]byte(timestamp + ":" + body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "x-webflow-timestamp", Values: [][]byte{[]byte(timestamp)}},
			{Name: "x-webflow-signature", Values: [][]byte{[]byte(hex.EncodeToString(mac.Sum(nil)))}},
		},
	}
}

func signed(body string) *v1.VerifyCallbackRequest { return signedAt(body, time.Now()) }

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

func resolve(t *testing.T, executor integrations.Executor, account string, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	require.NoError(t, err)
	return reply
}

func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	reply := callback(t, executor, signed(body))
	refs := reply.GetBusinessEvents().GetNotificationReferences()
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	require.Len(t, refs, 1)
	return refs[0]
}

func TestASubmissionIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor, payload(data))
		assert.Empty(t, s.sent)
		assert.Equal(t, "submission:6321ca84df3949bfc6752327", ref.GetDeliveryId())
		assert.Equal(t, "laura@example.com", ref.GetPerson().GetEmail())
		// The caller keeps the facts, so they hold no free text, no long number and no secret.
		jsontest.Same(t, ref.GetFacts(), jsontest.Of(object{
			"s": site, "f": "65429eadebe8a9f3a30f62d0", "l": "4e038d2c-6a1e-4953-7be9-a59a2b453177", "a": 1663158916,
			"e": "laura@example.com", "n": list{"email"}, "v": object{"Seats": "3", "Updates": "true", "my diagnosis is private": "true"},
		}))
		items := resolve(t, executor, site, ref).GetOperations().GetItems()
		require.Len(t, items, 2)
		identify, track := items[0], items[1]
		for _, item := range items {
			assert.Equal(t, ref.GetDeliveryId(), item.GetMessageId())
			assert.Empty(t, item.GetUserId())
		}
		assert.Equal(t, "laura@example.com", track.GetEmail())
		assert.Equal(t, int64(1663158916), track.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Form Submitted", track.GetTrack().GetAction())
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"laura@example.com"}`)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), properties)
		again := reference(t, executor, payload(data))
		assert.Equal(t, ref.GetDeliveryId(), again.GetDeliveryId())
	})
}

func TestAnAddressInAFieldThatAsksForNoneNamesNobody(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		ref := reference(t, executor, payload(object{"Friend": "friend@example.com"}))
		items := resolve(t, executor, site, ref).GetOperations().GetItems()
		require.Len(t, items, 1)
		assert.NotEmpty(t, items[0].GetIgnore().GetReason())
	})
}

func TestASubmissionThatNamesNoOnePersonIsIgnored(t *testing.T) {
	for name, body := range map[string]string{
		"two addresses":      payload(object{"email": "laura@example.com", "Friend": "friend@example.com"}),
		"no address":         payload(object{"email": "", "Note": "write to laura@example.com"}),
		"no submission time": jsontest.Edit(t, payload(data), jsontest.Remove("/payload/submittedAt")),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				events := callback(t, executor, signed(body)).GetBusinessEvents()
				require.Len(t, events.GetOperations(), 1)
				assert.NotEmpty(t, events.GetOperations()[0].GetIgnore().GetReason())
				assert.NotEmpty(t, events.GetDeliveryId())
			})
		})
	}
}

func TestACallbackIsRefused(t *testing.T) {
	body := payload(data)
	forged := signed(body)
	forged.Body = []byte(strings.Replace(body, "laura@", "other@", 1))
	unsigned := signed(body)
	unsigned.Headers = nil
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"forged":      {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":    {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"stale":       {signedAt(body, time.Now().Add(-6*time.Minute)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":    {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":      {signed(`{"triggerType":"form_submission","payload":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"other event": {signed(`{"triggerType":"site_publish","payload":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := callback(t, executor, tc.request)
				assert.Equal(t, tc.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				// Anyone can sign with an empty key.
				req := signedWith(payload(data), "", time.Now())
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestAResolveThatCannotReadTheFormSaysWhy(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor, payload(data))
		reply := resolve(t, executor, "another", ref)
		assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED, reply.GetIgnored())
		// The site's list is not found by a token of another site.
		s.status[formsCall] = http.StatusNotFound
		reply = resolve(t, executor, site, ref)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, reply.GetIssue().GetKind())
		for status, code := range map[int]string{http.StatusForbidden: "", http.StatusUnauthorized: "missing_scopes"} {
			s.status[formsCall], s.refusal = status, code
			reply = resolve(t, executor, site, ref)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, reply.GetIssue().GetKind(), "status %d", status)
		}
		s.refusal = ""
		s.status[formsCall] = 0
		s.answers[formsCall] = `{"forms":[],"pagination":{"total":0}}`
		reply = resolve(t, executor, site, ref)
		assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, reply.GetIgnored())
	})
}

func check(t *testing.T, executor integrations.Executor, account string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func TestConnectionIsNamedByTheSite(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{sitesCall: sites, formsCall: forms})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, "")
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		assert.Equal(t, site, report.GetAccountId())
		require.Len(t, report.GetSubscriptionTopics(), 1)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetSubscriptionTopics()[0].GetAvailability())
		s.answers[sitesCall] = jsontest.Of(object{"sites": list{object{"id": "other"}, object{"id": site}}})
		assert.Equal(t, site, check(t, executor, site).GetAccountId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, check(t, executor, "").GetIssue().GetKind())
		s.answers[sitesCall] = sites
		s.status[formsCall], s.refusal = http.StatusForbidden, "missing_scopes"
		topics := check(t, executor, "").GetSubscriptionTopics()
		require.Len(t, topics, 1)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, topics[0].GetIssue().GetKind())
	})
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		code   string
		issue  v1.IssueKind
	}{
		"a wrong token":     {http.StatusUnauthorized, "not_authorized", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"without the scope": {http.StatusUnauthorized, "missing_scopes", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"not found":         {http.StatusNotFound, "", v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(nil)
				s.status[sitesCall], s.refusal = tc.status, tc.code
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				report := check(t, executor, "")
				assert.Equal(t, tc.issue, report.GetIssue().GetKind())
				assert.Equal(t, []string{sitesCall}, s.sent)
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, TopicId: "submissions",
		Url: address, Active: active, VerificationSettings: settings,
	})
	require.NoError(t, err)
	return reply
}

func hooks(entries ...object) string {
	return jsontest.Of(object{"webhooks": append([]object{}, entries...)})
}

func hook(id, to string) object {
	return object{"id": id, "triggerType": "form_submission", "url": to}
}

func changes(s *service) []string {
	var all []string
	for _, call := range s.sent {
		if !strings.HasPrefix(call, "GET ") {
			all = append(all, call)
		}
	}
	return all
}

func TestASubscriptionMakesOneWebhookAndKeepsItsSecret(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			hooksCall:               hooks(hook("old", address), hook("theirs", "https://example.com/theirs")),
			makeCall:                jsontest.Of(object{"id": "new", "secretKey": secret}),
			"DELETE /webhooks/old":  ``,
			"DELETE /webhooks/new":  ``,
			"DELETE /webhooks/copy": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, nil)
		require.Nil(t, reply.GetIssue())
		saved := map[string]string{"webhookSecret": secret, "webhookId": "new"}
		require.Equal(t, saved, reply.GetVerificationSettings())
		assert.Equal(t, []string{makeCall, "DELETE /webhooks/old"}, changes(s))
		jsontest.Same(t, []byte(s.bodies[makeCall]), jsontest.Of(object{"triggerType": "form_submission", "url": address}))
		s.sent, s.answers[hooksCall] = nil, hooks(hook("new", address), hook("copy", address))
		again := subscribe(t, executor, true, reply.GetVerificationSettings())
		require.Nil(t, again.GetIssue())
		require.Equal(t, saved, again.GetVerificationSettings())
		assert.Equal(t, []string{"DELETE /webhooks/copy"}, changes(s))
		s.sent = nil
		off := subscribe(t, executor, false, again.GetVerificationSettings())
		assert.Nil(t, off.GetIssue())
		assert.Equal(t, []string{"DELETE /webhooks/copy", "DELETE /webhooks/new"}, changes(s))
	})
}

// An address is the subscription's own, so a webhook of another trigger to it is removed too.
func TestAWebhookOfAnotherTriggerAtTheAddressIsRemoved(t *testing.T) {
	each(t, func() *service {
		other := hook("other", address)
		other["triggerType"] = "page_created"
		return open(map[string]string{
			hooksCall:                hooks(other),
			makeCall:                 jsontest.Of(object{"id": "new", "secretKey": secret}),
			"DELETE /webhooks/other": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		assert.Nil(t, subscribe(t, executor, true, nil).GetIssue())
		assert.Equal(t, []string{makeCall, "DELETE /webhooks/other"}, changes(s))
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		call    string
		status  int
		issue   v1.IssueKind
		changes []string
	}{
		"another site":   {hooksCall, http.StatusNotFound, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"a wrong token":  {hooksCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"not allowed":    {makeCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{makeCall}},
		"forbidden":      {makeCall, http.StatusForbidden, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{makeCall}},
		"not published":  {makeCall, http.StatusConflict, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, []string{makeCall}},
		"throttled":      {makeCall, http.StatusTooManyRequests, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{makeCall}},
		"no secret made": {"", 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{makeCall, "DELETE /webhooks/new"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{hooksCall: hooks(), makeCall: `{"id":"new"}`, "DELETE /webhooks/new": ``})
				if tc.status != 0 {
					s.status[tc.call] = tc.status
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := subscribe(t, executor, true, nil)
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
				assert.Equal(t, tc.changes, changes(s))
			})
		})
	}
}

func submission(id, submitted string, data object) object {
	return object{"id": id, "dateSubmitted": submitted, "formResponse": data}
}

func submissions(items ...object) string {
	return jsontest.Of(object{"formSubmissions": append([]object{}, items...), "pagination": object{"total": len(items)}})
}

const (
	firstCall  = "GET /sites/" + site + "/forms/65429eadebe8a9f3a30f62d0/submissions"
	secondCall = "GET /sites/" + site + "/forms/75429eadebe8a9f3a30f62d0/submissions"
)

func read(t *testing.T, executor integrations.Executor, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, StreamId: "submissions",
		SyncMode: "backfill", Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: "2023-01-01T00:00:00Z"},
	})
	require.NoError(t, err)
	return page
}

func TestPastSubmissionsAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	full := []object{
		submission("6321ca84df3949bfc6752327", "2022-09-14T12:35:16.117Z", data),
		submission("atBound", "2023-01-01T00:00:00Z", data),
		submission("two", "2022-09-14T12:35:16Z", object{"email": "laura@example.com", "Friend": "friend@example.com"}),
		submission("friend", "2022-09-14T12:35:16Z", object{"Friend": "friend@example.com"}),
	}
	for i := len(full); i < 100; i++ {
		full = append(full, submission("later"+strconv.Itoa(i), "2024-01-01T00:00:00Z", data))
	}
	each(t, func() *service {
		return open(map[string]string{formsCall: forms, firstCall: submissions(full...), secondCall: submissions()})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		require.Len(t, first.GetOperations(), 3)
		assert.False(t, first.GetComplete())
		assert.Equal(t, []string{formsCall, firstCall}, s.sent)
		assert.Equal(t, url.Values{"limit": {"100"}, "offset": {"0"}}, s.queries[firstCall])
		event := first.GetOperations()[0].GetEvent()
		assert.Equal(t, "submission:6321ca84df3949bfc6752327", event.GetMessageId())
		assert.Equal(t, "laura@example.com", event.GetEmail())
		assert.Equal(t, int64(1663158916), event.GetOccurredAt().GetSeconds())
		assert.Nil(t, event.GetTrack().GetConsentSubmission())
		jsontest.Same(t, event.GetTrack().GetPropertiesJson(), properties)
		two, friend := first.GetOperations()[1].GetSkipped(), first.GetOperations()[2].GetSkipped()
		assert.Equal(t, "two", two.GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, two.GetReason())
		assert.Equal(t, "friend", friend.GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, friend.GetReason())
		const firstForm, secondForm = "GET /forms/65429eadebe8a9f3a30f62d0", "GET /forms/75429eadebe8a9f3a30f62d0"
		s.answers[firstCall] = submissions()
		s.answers[firstForm] = jsontest.Of(object{
			"id": "65429eadebe8a9f3a30f62d0", "siteId": site, "displayName": "Contact Us",
			"fields": object{"a": object{"displayName": "email", "type": "Email"}},
		})
		s.answers[secondForm] = jsontest.Of(object{"id": "75429eadebe8a9f3a30f62d0", "siteId": site, "fields": object{}})
		s.sent = nil
		second := read(t, executor, first.GetCheckpoint())
		assert.False(t, second.GetComplete())
		// The list of forms is not read again.
		assert.Equal(t, []string{firstForm, firstCall}, s.sent)
		assert.Equal(t, url.Values{"limit": {"100"}, "offset": {"100"}}, s.queries[firstCall])
		s.sent = nil
		last := read(t, executor, second.GetCheckpoint())
		assert.True(t, last.GetComplete())
		assert.Equal(t, []string{secondForm, secondCall}, s.sent)
		// A form deleted since gives way to the next.
		s.sent = nil
		page := read(t, executor, []byte(`{"f":"70000000","o":100}`))
		assert.True(t, page.GetComplete())
		assert.Equal(t, []string{"GET /forms/70000000", formsCall, secondCall}, s.sent)
		assert.Equal(t, url.Values{"limit": {"100"}, "offset": {"0"}}, s.queries[secondCall])
	})
}

func TestARefusedImportSaysWhy(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{formsCall: forms})
		s.status[firstCall] = http.StatusForbidden
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		page := read(t, executor, nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, page.GetIssue().GetKind())
		assert.Empty(t, page.GetCheckpoint())
		assert.Equal(t, []string{formsCall, firstCall}, s.sent)
	})
}

type many struct {
	total int
	lists atomic.Int32
}

func (m *many) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{"formSubmissions":[],"pagination":{"total":0}}`
	switch {
	case strings.HasSuffix(req.URL.Path, "/forms"):
		m.lists.Add(1)
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		all := []object{}
		for i := offset; i < min(offset+100, m.total); i++ {
			all = append(all, object{"id": fmt.Sprintf("f%05d", i), "fields": object{}})
		}
		body = jsontest.Of(object{"forms": all, "pagination": object{"total": m.total}})
	case strings.HasPrefix(req.URL.Path, "/v2/forms/"):
		body = `{"id":"f00000","fields":{}}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestEveryFormOfALargeSiteIsRead(t *testing.T) {
	service := &many{total: 1205}
	adapter := webflow.New(&http.Client{Transport: service})
	request := &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, StreamId: "submissions",
		SyncMode: "backfill",
	}
	pages := 0
	for {
		page, err := adapter.ImportStreams.ReadImportPage(t.Context(), request)
		require.NoError(t, err, "page %d", pages)
		require.Nil(t, page.GetIssue(), "page %d", pages)
		require.LessOrEqual(t, len(page.GetCheckpoint()), 8192, "page %d", pages)
		pages++
		if page.GetComplete() {
			break
		}
		request.Checkpoint = page.GetCheckpoint()
	}
	assert.Equal(t, 1205, pages)
	// The list of 13 pages is read once for every 101 forms.
	assert.Equal(t, int32(12*13), service.lists.Load())
}

func TestAListOfFormsPastTheBoundIsAnErrorAndNoEnd(t *testing.T) {
	adapter := webflow.New(&http.Client{Transport: &many{total: 10001}})
	_, err := adapter.ImportStreams.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, StreamId: "submissions",
		SyncMode: "backfill",
	})
	assert.ErrorContains(t, err, "invalid Webflow response")
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	s := open(map[string]string{sitesCall: sites, formsCall: forms})
	require.NoError(t, registry.Register(webflow.New(&http.Client{Transport: s})))
	integrationstest.SettingsVersions(t, registry, webflow.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

// The documentation makes the list of submissions optional, so the pagination tells a page from another
// answer.
func TestAPageWithoutItsPaginationIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {submissions(), v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(map[string]string{formsCall: forms, firstCall: test.body}) },
				func(t *testing.T, executor integrations.Executor, _ *service) {
					page := read(t, executor, nil)
					// Another form of the import follows an empty one.
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.False(t, page.GetComplete())
					assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, len(page.GetCheckpoint()) != 0)
				})
		})
	}
}

func TestAListOfFormsWithoutItsListIsNoEnd(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: `{"pagination":{"total":0}}`}) },
		func(t *testing.T, executor integrations.Executor, _ *service) {
			page := read(t, executor, nil)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, page.GetIssue().GetKind())
			assert.False(t, page.GetComplete())
		})
}
