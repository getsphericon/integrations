package jotform_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/jotform"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	key     = "jf-example-key"
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address = "https://app.example.com/hooks/example?source=a"
	hooked  = "https://app.example.com/hooks/example?source=a&token=ABCDEFGHIJKLMNOPQRSTUVWX23"
	owner   = "us:workshop"
)

var credentials = map[string]string{"apiKey": key}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// service answers "METHOD /path" with a content and keeps the requests it was sent.
type service struct {
	host    string
	answers map[string]string
	status  map[string]int
	message string
	mutex   sync.Mutex
	sent    []string
	queries []url.Values
	bodies  []string
	// raw are answers given as they are, outside the envelope.
	raw map[string]string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != s.host || req.Header.Get("APIKEY") != key {
		return nil, fmt.Errorf("unexpected host or key")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + req.URL.Path
	s.sent = append(s.sent, call)
	s.queries = append(s.queries, req.URL.Query())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{}`
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, jsontest.Of(object{"responseCode": 200, "message": "success", "content": json.RawMessage(known)})
	}
	if raw, ok := s.raw[call]; ok {
		status, answer = http.StatusOK, raw
	}
	if set := s.status[call]; set != 0 {
		message := s.message
		if message == "" {
			message = "private-value"
		}
		status, answer = set, jsontest.Of(object{"message": message})
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusFound {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func open(answers map[string]string) *service {
	return &service{host: "api.jotform.com", answers: answers, status: map[string]int{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(jotform.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

const (
	userCall      = "GET /user"
	formCall      = "GET /form/251"
	questionsCall = "GET /form/251/questions"
	pastCall      = "GET /form/251/submissions"
	oneCall       = "GET /submission/624"
	hooksCall     = "GET /form/251/webhooks"
	makeCall      = "POST /form/251/webhooks"

	user  = `{"username":"workshop","email":"owner@example.com"}`
	form  = `{"id":"251","username":"workshop","title":"Workshop registration"}`
	plain = `{"id":"252","username":"workshop","title":"Plain"}`
)

const questions = `{
	"1":{"qid":"1","type":"control_head","text":"Sign up"},
	"2":{"qid":"2","type":"control_email","text":"E-mail"},
	"3":{"qid":"3","type":"control_fullname","text":"Name"},
	"4":{"qid":"4","type":"control_phone","text":"Phone"},
	"5":{"qid":"5","type":"control_dropdown","text":"Session","options":"Morning|Evening"},
	"6":{"qid":"6","type":"control_checkbox","text":"Topics","options":"Go|Rust"},
	"7":{"qid":"7","type":"control_radio","text":"City","options":"London|Sydney"},
	"8":{"qid":"8","type":"control_rating","text":"Rating"},
	"9":{"qid":"9","type":"control_datetime","text":"Date"},
	"10":{"qid":"10","type":"control_textbox","text":"Company"},
	"11":{"qid":"11","type":"control_textarea","text":"Notes"},
	"12":{"qid":"12","type":"control_email","text":"Confirm e-mail"}
}`

func given(answers object) object {
	all := object{}
	for id, answer := range answers {
		all[id] = object{"answer": answer}
	}
	return all
}

func submission(id, created, status string, answers any) object {
	return object{"id": id, "form_id": "251", "created_at": created, "status": status, "answers": answers}
}

var answered = given(object{
	"2": "laura@example.com", "3": object{"first": "Laura", "last": "Smith"}, "4": object{"full": "+1 (415) 555-0123"}, "5": "Morning",
	"6": object{"0": "Go", "other": "private-value"}, "7": "private-value", "8": "4", "9": object{"year": "2023", "month": "06", "day": "28"},
	"10": "private-value", "11": "private-value", "12": "laura@example.com",
})

const properties = `{"answers":{"Date":"2023-06-28","Rating":4,"Session":"Morning","Topics":["Go"]},
	"formId":"251","formTitle":"Workshop registration","responseId":"624"}`

func posted(fields map[string]string) *v1.VerifyCallbackRequest {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range fields {
		_ = writer.WriteField(name, value)
	}
	_ = writer.Close()
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion}, Method: http.MethodPost, Url: hooked, Body: body.Bytes(),
		Settings: map[string]string{"webhookToken": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte(writer.FormDataContentType())}}},
	}
}

func sent() *v1.VerifyCallbackRequest {
	return posted(map[string]string{"formID": "251", "submissionID": "624", "rawRequest": `{"q2_email":"other@example.com"}`})
}

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

func reference(t *testing.T, executor integrations.Executor) *v1.NotificationReference {
	t.Helper()
	reply := callback(t, executor, sent())
	refs := reply.GetBusinessEvents().GetNotificationReferences()
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	require.Len(t, refs, 1)
	return refs[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: owner, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	require.NoError(t, err)
	return reply
}

func live(answers object) map[string]string {
	return map[string]string{
		userCall: user, formCall: form, questionsCall: questions,
		oneCall: jsontest.Of(submission("624", "2023-06-28 11:00:21", "ACTIVE", answers)),
	}
}

func TestASubmissionIsReadAndIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(live(answered)) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor)
		assert.Empty(t, s.sent)
		assert.Equal(t, "624", ref.GetId())
		assert.Equal(t, "submission:624", ref.GetDeliveryId())
		assert.Nil(t, ref.GetPerson())
		// The callback is not signed, so nothing it says of the person is kept.
		jsontest.Same(t, ref.GetFacts(), `{"f":"251"}`)
		items := resolve(t, executor, ref).GetOperations().GetItems()
		require.Len(t, items, 2)
		assert.Equal(t, []string{formCall, oneCall, questionsCall}, s.sent)
		identify, track := items[0], items[1]
		for _, item := range items {
			assert.Equal(t, "submission:624", item.GetMessageId())
			assert.Empty(t, item.GetUserId())
		}
		assert.Equal(t, "laura@example.com", track.GetEmail())
		assert.Equal(t, int64(1687964421), track.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Form Submitted", track.GetTrack().GetAction())
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Smith","phone":"+14155550123"}`)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), properties)
	})
}

func TestASubmissionThatNamesNoOnePersonIsIgnored(t *testing.T) {
	for name, answers := range map[string]object{
		"two addresses":           given(object{"2": "laura@example.com", "12": "friend@example.com"}),
		"an address in a textbox": given(object{"10": "laura@example.com"}),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(live(answers)) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				items := resolve(t, executor, reference(t, executor)).GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.NotEmpty(t, items[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestASubmissionTheAccountDoesNotHaveIsIgnored(t *testing.T) {
	const (
		notFound = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		denied   = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED
	)
	each(t, func() *service { return open(live(answered)) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor)
		for status, reason := range map[int]v1.NotificationIgnoreReason{
			http.StatusNotFound: notFound, http.StatusForbidden: denied, http.StatusUnauthorized: denied,
		} {
			s.status[oneCall] = status
			assert.Equal(t, reason, resolve(t, executor, ref).GetIgnored(), "status %d", status)
		}
		for status, issue := range map[int]v1.IssueKind{
			http.StatusTooManyRequests: v1.IssueKind_ISSUE_KIND_THROTTLED,
			http.StatusBadGateway:      v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		} {
			s.status[oneCall] = status
			assert.Equal(t, issue, resolve(t, executor, ref).GetIssue().GetKind(), "status %d", status)
		}
		s.status[oneCall] = 0
		s.answers[oneCall] = jsontest.Of(submission("624", "2023-06-28 11:00:21", "DELETED", answered))
		assert.Equal(t, notFound, resolve(t, executor, ref).GetIgnored(), "deleted")
		// A key of another account is not read with.
		s.answers[userCall], s.answers[formCall] = `{"username":"another"}`, `{"username":"another"}`
		s.sent = nil
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, resolve(t, executor, ref).GetIssue().GetKind(), "another account")
		assert.NotContains(t, s.sent, oneCall)
		s.status[formCall], s.status[userCall] = http.StatusUnauthorized, http.StatusUnauthorized
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, resolve(t, executor, ref).GetIssue().GetKind(), "wrong key")
	})
}

func TestACallbackIsChecked(t *testing.T) {
	forged := sent()
	forged.Url = "https://app.example.com/hooks/example?source=a&token=wrong"
	bare := sent()
	bare.Url = address
	unnamed := sent()
	unnamed.Headers = nil
	encoded := sent()
	encoded.Body = []byte(url.Values{"formID": {"251"}, "submissionID": {"624"}}.Encode())
	encoded.Headers = []*v1.CallbackHeader{{Name: "content-type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}}
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"wrong token": {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no token":    {bare, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no type":     {unnamed, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":      {posted(map[string]string{"formID": "251"}), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a path":      {posted(map[string]string{"formID": "251", "submissionID": "../user"}), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"url encoded": {encoded, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				assert.Equal(t, tc.outcome, callback(t, executor, tc.request).GetOutcome())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				// The address carries the empty token, which is all that an empty secret asks of it.
				req := sent()
				req.Url = "https://app.example.com/hooks/example?source=a&token="
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func TestConnectionIsNamedByTheRegionAndTheUser(t *testing.T) {
	for region, host := range map[string]string{"us": "api.jotform.com", "eu": "eu-api.jotform.com", "hipaa": "hipaa-api.jotform.com"} {
		t.Run(region, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{userCall: user, "GET /user/forms": `[]`})
				s.host = host
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				report := check(t, executor, map[string]string{"apiKey": key, "region": region})
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Equal(t, region+":workshop", report.GetAccountId())
				require.NotEmpty(t, report.GetSubscriptionTopics())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetSubscriptionTopics()[0].GetAvailability())
			})
		})
	}
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, map[string]string{"apiKey": key, "region": "example.com"})
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, report.GetIssue().GetKind())
		assert.Empty(t, s.sent)
	})
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
		issue   v1.IssueKind
	}{
		{http.StatusUnauthorized, "", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{http.StatusForbidden, "", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{http.StatusForbidden, "API-Limit exceeded", v1.IssueKind_ISSUE_KIND_THROTTLED},
		{http.StatusNotFound, "", v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{http.StatusTooManyRequests, "", v1.IssueKind_ISSUE_KIND_THROTTLED},
		{http.StatusBadGateway, "", v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{http.StatusFound, "", v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status[userCall], s.message = tc.status, tc.message
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			assert.Equal(t, tc.issue, check(t, executor, credentials).GetIssue().GetKind(), "status %d %s", tc.status, tc.message)
			assert.Equal(t, []string{userCall}, s.sent, "status %d %s", tc.status, tc.message)
		})
	}
}

func TestAnAnswerWithoutItsContentIsAnOutage(t *testing.T) {
	for _, body := range []string{"private-value", `{"responseCode":200}`} {
		each(t, func() *service {
			s := open(nil)
			s.raw = map[string]string{userCall: body}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, credentials)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind(), body)
			assert.NotContains(t, report.String(), "private-value")
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, forms string, settings map[string]string, earlier ...string) *v1.TopicSubscriptionResponse {
	t.Helper()
	var previous []*v1.TopicParameters
	for _, ids := range earlier {
		previous = append(previous, &v1.TopicParameters{Values: map[string]string{"formIds": ids}})
	}
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: owner, Access: integrations.ByCredentials(credentials)}, TopicId: "submissions",
		Url: address, Active: active, Parameters: map[string]string{"formIds": forms},
		VerificationSettings: settings, PreviousParameters: previous,
	})
	require.NoError(t, err)
	return reply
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

func TestASubscriptionAddsATokenToTheAddress(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{userCall: user, hooksCall: `[]`, makeCall: `{}`})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret})
		assert.Nil(t, reply.GetIssue())
		assert.Empty(t, reply.GetVerificationSettings())
		require.Len(t, s.bodies, 1)
		body, err := url.ParseQuery(s.bodies[0])
		require.NoError(t, err)
		assert.Equal(t, url.Values{"webhookURL": {hooked}}, body)
	})
}

func TestARepeatKeepsTheTokenAndOneWebhook(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			userCall: user,
			// The first is another's, and the address can come escaped.
			hooksCall: jsontest.Of(object{
				"0": "https://example.com/theirs", "1": strings.ReplaceAll(hooked, "&", "&amp;"),
				"2": "https://app.example.com/hooks/example?source=a&token=old", "3": hooked,
			}),
			"DELETE /form/251/webhooks/1": `{}`, "DELETE /form/251/webhooks/2": `{}`, "DELETE /form/251/webhooks/3": `{}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}, "251")
		assert.Nil(t, reply.GetIssue())
		assert.Empty(t, reply.GetVerificationSettings())
		const first, second, third = "DELETE /form/251/webhooks/1", "DELETE /form/251/webhooks/2", "DELETE /form/251/webhooks/3"
		// One of the two that carry the token is kept, and the last is removed first.
		assert.Contains(t, [][]string{{third, second}, {second, first}}, changes(s))
		s.sent = nil
		assert.Nil(t, subscribe(t, executor, false, "251", nil).GetIssue())
		assert.Equal(t, []string{third, second, first}, changes(s))
		// A dropped form that is gone is no failure.
		assert.Nil(t, subscribe(t, executor, false, "", nil, "999").GetIssue())
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		forms, call string
		status      int
		issue       v1.IssueKind
	}{
		"no forms named": {"", "", 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a form gone":    {"251", hooksCall, http.StatusNotFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a wrong key":    {"251", userCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a read key":     {"251", makeCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":      {"251", makeCall, http.StatusTooManyRequests, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{userCall: user, hooksCall: `[]`, makeCall: `{}`})
				if tc.status != 0 {
					s.status[tc.call] = tc.status
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := subscribe(t, executor, true, tc.forms, map[string]string{"webhookToken": secret})
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
			})
		})
	}
	each(t, func() *service { return open(map[string]string{userCall: `{"username":"another"}`}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret})
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, reply.GetIssue().GetKind(), "another account")
		assert.Equal(t, []string{userCall}, s.sent)
	})
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: owner, Access: integrations.ByCredentials(credentials)}, StreamId: "submissions",
		SyncMode: "backfill", Parameters: map[string]string{"formIds": "251,252"}, Checkpoint: checkpoint,
		// 2023-07-01 00:00 in US Eastern time.
		Window: &v1.ImportReadWindow{OccurredBefore: "2023-07-01T04:00:00Z"},
	})
	require.NoError(t, err)
	return page
}

func TestPastSubmissionsAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	items := []object{
		submission("624", "2023-06-28 11:00:21", "ACTIVE", answered),
		submission("625", "2023-07-01 00:00:00", "ACTIVE", answered),
		submission("626", "2023-06-28 11:00:21", "DELETED", answered),
		submission("627", "2023-06-28 11:00:21", "ACTIVE", given(object{"5": "Morning"})),
		submission("628", "", "ACTIVE", answered),
		submission("629", "2023-06-28 11:00:21", "ACTIVE", given(object{"2": "laura@example.com", "12": "friend@example.com"})),
	}
	for i := len(items); i < 100; i++ {
		items = append(items, submission(strconv.Itoa(700+i), "2024-01-01 00:00:00", "ACTIVE", answered))
	}
	each(t, func() *service {
		return open(map[string]string{
			userCall: user, formCall: form, questionsCall: questions, pastCall: jsontest.Of(items),
			"GET /form/252": plain, "GET /form/252/questions": `{}`, "GET /form/252/submissions": `[]`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		require.Len(t, first.GetOperations(), 4)
		assert.False(t, first.GetComplete())
		require.Equal(t, []string{formCall, questionsCall, pastCall}, s.sent)
		assert.Equal(t, url.Values{"limit": {"100"}, "offset": {"0"}, "orderby": {"created_at"}}, s.queries[2])
		event := first.GetOperations()[0].GetEvent()
		assert.Equal(t, "submission:624", event.GetMessageId())
		assert.Equal(t, "laura@example.com", event.GetEmail())
		assert.Equal(t, int64(1687964421), event.GetOccurredAt().GetSeconds())
		assert.Nil(t, event.GetTrack().GetConsentSubmission())
		jsontest.Same(t, event.GetTrack().GetPropertiesJson(), properties)
		var skipped []string
		for _, operation := range first.GetOperations()[1:] {
			skipped = append(skipped, operation.GetSkipped().GetExternalId()+" "+operation.GetSkipped().GetReason().String())
		}
		assert.Equal(t, []string{
			"627 SKIPPED_RECORD_REASON_INVALID", "628 SKIPPED_RECORD_REASON_INVALID", "629 SKIPPED_RECORD_REASON_UNREPRESENTABLE",
		}, skipped)
		s.answers[pastCall] = `[]`
		second := read(t, executor, first.GetCheckpoint())
		assert.False(t, second.GetComplete())
		assert.Equal(t, pastCall, s.sent[len(s.sent)-1])
		assert.Equal(t, url.Values{"limit": {"100"}, "offset": {"100"}, "orderby": {"created_at"}}, s.queries[len(s.queries)-1])
		last := read(t, executor, second.GetCheckpoint())
		assert.True(t, last.GetComplete())
		assert.Equal(t, "GET /form/252/submissions", s.sent[len(s.sent)-1])
	})
}

func TestARefusedImportSaysWhy(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		http.StatusUnauthorized:    v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusForbidden:       v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		http.StatusNotFound:        v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusTooManyRequests: v1.IssueKind_ISSUE_KIND_THROTTLED,
		http.StatusBadGateway:      v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		http.StatusFound:           v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED,
	} {
		each(t, func() *service {
			s := open(map[string]string{userCall: user, formCall: form, questionsCall: questions})
			s.status[pastCall] = status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			// A refused form asks whose the key is.
			calls := []string{formCall, questionsCall, pastCall}
			if status == http.StatusUnauthorized {
				calls = append(calls, userCall)
			}
			page := read(t, executor, nil)
			assert.Equal(t, issue, page.GetIssue().GetKind(), "status %d", status)
			assert.Empty(t, page.GetCheckpoint(), "status %d", status)
			assert.Equal(t, calls, s.sent, "status %d", status)
		})
	}
}

func TestAnAccountOfAnotherHostIsToSetUp(t *testing.T) {
	const moved = `{"responseCode":301,"message":"","location":"https://eu-api.jotform.com/user"}`
	for name, change := range map[string]func(*service){
		"by the answer's code": func(s *service) { s.raw = map[string]string{userCall: moved} },
		"by the status":        func(s *service) { s.status[userCall] = http.StatusMovedPermanently },
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(nil)
				change(s)
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, check(t, executor, credentials).GetIssue().GetKind())
				reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, reply.GetIssue().GetKind())
			})
		})
	}
}

func TestAFormTheKeyMayNotReadIsToSetUpAndKeepsNoOtherWaiting(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{
			userCall: user, hooksCall: `[]`, makeCall: `{}`, "GET /form/252/webhooks": `[]`, "POST /form/252/webhooks": `{}`,
		})
		s.status["GET /form/999/webhooks"], s.status[formCall] = http.StatusUnauthorized, http.StatusUnauthorized
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "251,999,252", map[string]string{"webhookToken": secret})
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, reply.GetIssue().GetKind())
		assert.Empty(t, reply.GetVerificationSettings())
		assert.Equal(t, []string{makeCall, "POST /form/252/webhooks"}, changes(s))
		// A dropped one counts as gone.
		assert.Nil(t, subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}, "251,999").GetIssue())
		assert.Nil(t, subscribe(t, executor, false, "251,999,252", nil).GetIssue())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, read(t, executor, nil).GetIssue().GetKind())
	})
}

func TestASubmissionWithNoAnswersDoesNotFailItsPage(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			userCall: user, formCall: form, questionsCall: questions,
			pastCall: jsontest.Of(list{submission("624", "2023-06-28 11:00:21", "ACTIVE", list{})}),
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		page := read(t, executor, nil)
		assert.Nil(t, page.GetIssue())
		require.Len(t, page.GetOperations(), 1)
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, page.GetOperations()[0].GetSkipped().GetReason())
	})
}

func TestNoAnswerOfAHIPAAAccountIsAProperty(t *testing.T) {
	each(t, func() *service {
		s := open(live(answered))
		s.answers[pastCall] = jsontest.Of(list{submission("624", "2023-06-28 11:00:21", "ACTIVE", answered)})
		s.host = "hipaa-api.jotform.com"
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		hipaa := map[string]string{"apiKey": key, "region": "hipaa"}
		reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account:   &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: "hipaa:workshop", Access: integrations.ByCredentials(hipaa)},
			Reference: reference(t, executor),
		})
		require.NoError(t, err)
		require.Len(t, reply.GetOperations().GetItems(), 2)
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: "hipaa:workshop", Access: integrations.ByCredentials(hipaa)}, StreamId: "submissions",
			SyncMode: "backfill", Parameters: map[string]string{"formIds": "251"},
		})
		require.NoError(t, err)
		require.Len(t, page.GetOperations(), 1)
		for _, track := range []*v1.EventSourceTrack{reply.GetOperations().GetItems()[1].GetTrack(), page.GetOperations()[0].GetEvent().GetTrack()} {
			jsontest.Same(t, track.GetPropertiesJson(), `{"formId":"251","formTitle":"Workshop registration","responseId":"624"}`)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(jotform.New(&http.Client{Transport: open(map[string]string{userCall: user, "GET /user/forms": `[]`})})))
	integrationstest.SettingsVersions(t, registry, jotform.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

func TestAPageWithoutItsSubmissionsIsNotTheEnd(t *testing.T) {
	const unavailable = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	for body, want := range map[string]*v1.Issue{
		`{"responseCode":200,"content":[]}`: nil, `{"responseCode":200}`: {Kind: unavailable}, `{"responseCode":200,"content":null}`: {Kind: unavailable},
	} {
		each(t, func() *service {
			s := open(map[string]string{formCall: form, questionsCall: questions})
			s.raw = map[string]string{pastCall: body}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			// An empty form is done, and the read goes on to the next one.
			page := read(t, executor, nil)
			assert.Equal(t, want == nil, len(page.GetCheckpoint()) != 0, body)
			assert.Empty(t, cmp.Diff(want, page.GetIssue(), protocmp.Transform()), body)
			assert.False(t, page.GetComplete(), body)
		})
	}
}
