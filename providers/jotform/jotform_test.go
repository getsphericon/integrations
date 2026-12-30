package jotform_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/jotform"
)

const (
	key     = "jf-example-key"
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address = "https://app.example.com/hooks/example?source=a"
	hooked  = "https://app.example.com/hooks/example?source=a&token=" + secret
	owner   = "us:workshop"
)

var credentials = map[string]string{"apiKey": key}

// service answers "METHOD /path" with a content and keeps the requests it was sent.
type service struct {
	host    string
	answers map[string]string
	status  map[string]int
	message string
	mutex   sync.Mutex
	sent    []string
	queries []string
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
	s.queries = append(s.queries, req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{}`
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, `{"responseCode":200,"message":"success","content":`+known+`}`
		if !json.Valid([]byte(known)) {
			answer = known
		}
	}
	if raw, ok := s.raw[call]; ok {
		status, answer = http.StatusOK, raw
	}
	if set := s.status[call]; set != 0 {
		message := s.message
		if message == "" {
			message = "private-value"
		}
		status, answer = set, `{"message":"`+message+`"}`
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
			if err := registry.Register(jotform.New(&http.Client{Transport: s})); err != nil {
				t.Fatal(err)
			}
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

func given(answers map[string]string) string {
	var all []string
	for id, answer := range answers {
		all = append(all, `"`+id+`":{"answer":`+answer+`}`)
	}
	slices.Sort(all)
	return "{" + strings.Join(all, ",") + "}"
}

func submission(id, created, status, answers string) string {
	return `{"id":"` + id + `","form_id":"251","created_at":"` + created + `","status":"` + status + `","answers":` + answers + `}`
}

var answered = given(map[string]string{
	"2": `"laura@example.com"`, "3": `{"first":"Laura","last":"Smith"}`, "4": `{"full":"+1 (415) 555-0123"}`, "5": `"Morning"`,
	"6": `{"0":"Go","other":"private-value"}`, "7": `"private-value"`, "8": `"4"`, "9": `{"year":"2023","month":"06","day":"28"}`,
	"10": `"private-value"`, "11": `"private-value"`, "12": `"laura@example.com"`,
})

const properties = `{"answers":{"Date":"2023-06-28","Rating":4,"Session":"Morning","Topics":["Go"]},` +
	`"formId":"251","formTitle":"Workshop registration","responseId":"624"}`

func object(t *testing.T, raw []byte) string {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	normal, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(normal)
}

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
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func reference(t *testing.T, executor integrations.Executor) *v1.NotificationReference {
	t.Helper()
	reply := callback(t, executor, sent())
	refs := reply.GetBusinessEvents().GetNotificationReferences()
	if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(refs) != 1 {
		t.Fatalf("reply = %v", reply)
	}
	return refs[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: owner, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func live(answers string) map[string]string {
	return map[string]string{
		userCall: user, formCall: form, questionsCall: questions, oneCall: submission("624", "2023-06-28 11:00:21", "ACTIVE", answers),
	}
}

func TestASubmissionIsReadAndIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(live(answered)) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor)
		if len(s.sent) != 0 || ref.GetId() != "624" || ref.GetDeliveryId() != "submission:624" || ref.GetPerson() != nil ||
			strings.Contains(string(ref.GetFacts()), "example.com") {
			t.Fatalf("ref = %v after %v", ref, s.sent)
		}
		items := resolve(t, executor, ref).GetOperations().GetItems()
		if len(items) != 2 || !slices.Equal(s.sent, []string{formCall, oneCall, questionsCall}) {
			t.Fatalf("items = %v after %v", items, s.sent)
		}
		identify, track := items[0], items[1]
		if identify.GetMessageId() != "submission:624" || track.GetMessageId() != "submission:624" || track.GetUserId() != "" ||
			track.GetEmail() != "laura@example.com" || track.GetOccurredAt().GetSeconds() != 1687964421 ||
			track.GetTrack().GetAction() != "Form Submitted" || track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("items = %v", items)
		}
		want := `{"email":"laura@example.com","firstName":"Laura","lastName":"Smith","phone":"+14155550123"}`
		if got := object(t, identify.GetIdentify().GetTraitsJson()); got != want {
			t.Errorf("traits = %s", got)
		}
		if got := object(t, track.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("properties = %s", got)
		}
	})
}

func TestASubmissionThatNamesNoOnePersonIsIgnored(t *testing.T) {
	for name, answers := range map[string]string{
		"two addresses":           given(map[string]string{"2": `"laura@example.com"`, "12": `"friend@example.com"`}),
		"an address in a textbox": given(map[string]string{"10": `"laura@example.com"`}),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(live(answers)) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				items := resolve(t, executor, reference(t, executor)).GetOperations().GetItems()
				if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
					t.Fatalf("items = %v", items)
				}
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
			if reply := resolve(t, executor, ref); reply.GetIgnored() != reason {
				t.Fatalf("%d: %v", status, reply)
			}
		}
		for status, issue := range map[int]v1.IssueKind{
			http.StatusTooManyRequests: v1.IssueKind_ISSUE_KIND_THROTTLED,
			http.StatusBadGateway:      v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		} {
			s.status[oneCall] = status
			if reply := resolve(t, executor, ref); reply.GetIssue().GetKind() != issue {
				t.Fatalf("%d: %v", status, reply)
			}
		}
		s.status[oneCall] = 0
		s.answers[oneCall] = submission("624", "2023-06-28 11:00:21", "DELETED", answered)
		if reply := resolve(t, executor, ref); reply.GetIgnored() != notFound {
			t.Fatalf("deleted: %v", reply)
		}
		// A key of another account is not read with.
		s.answers[userCall], s.answers[formCall] = `{"username":"another"}`, `{"username":"another"}`
		if reply := resolve(t, executor, ref); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("another account: %v", reply)
		}
		s.status[formCall], s.status[userCall] = http.StatusUnauthorized, http.StatusUnauthorized
		if reply := resolve(t, executor, ref); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("wrong key: %v", reply)
		}
	})
}

func TestACallbackIsChecked(t *testing.T) {
	forged := sent()
	forged.Url = address + "&token=wrong"
	bare := sent()
	bare.Url = address
	unconfigured := sent()
	unconfigured.Settings = nil
	unnamed := sent()
	unnamed.Headers = nil
	encoded := sent()
	encoded.Body = []byte("formID=251&submissionID=624")
	encoded.Headers = []*v1.CallbackHeader{{Name: "content-type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}}
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"wrong token":    {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no token":       {bare, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not configured": {unconfigured, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no type":        {unnamed, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":         {posted(map[string]string{"formID": "251"}), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a path":         {posted(map[string]string{"formID": "251", "submissionID": "../user"}), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"url encoded":    {encoded, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				if reply := callback(t, executor, tc.request); reply.GetOutcome() != tc.outcome {
					t.Fatalf("reply = %v", reply)
				}
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestConnectionIsNamedByTheRegionAndTheUser(t *testing.T) {
	for region, host := range map[string]string{"us": "api.jotform.com", "eu": "eu-api.jotform.com", "hipaa": "hipaa-api.jotform.com"} {
		each(t, func() *service {
			s := open(map[string]string{userCall: user, "GET /user/forms": `[]`})
			s.host = host
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, map[string]string{"apiKey": key, "region": region})
			if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != region+":workshop" ||
				report.GetSubscriptionTopics()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("report = %v", report)
			}
		})
	}
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, map[string]string{"apiKey": key, "region": "example.com"})
		if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(s.sent) != 0 {
			t.Fatalf("report = %v", report)
		}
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
			if report := check(t, executor, credentials); report.GetIssue().GetKind() != tc.issue || len(s.sent) != 1 {
				t.Fatalf("%d: report = %v after %v", tc.status, report, s.sent)
			}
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
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || strings.Contains(report.String(), "private-value") {
				t.Fatalf("report = %v", report)
			}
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
	if err != nil {
		t.Fatal(err)
	}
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
		if reply.GetIssue().GetKind() != 0 || len(reply.GetVerificationSettings()) != 0 || len(s.bodies) != 1 {
			t.Fatalf("reply = %v", reply)
		}
		body, err := url.ParseQuery(s.bodies[0])
		if err != nil || body.Get("webhookURL") != "https://app.example.com/hooks/example?source=a&token="+secret {
			t.Fatalf("body = %s", s.bodies[0])
		}
	})
}

func TestARepeatKeepsTheTokenAndOneWebhook(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			userCall: user,
			// The first is another's, and the address can come escaped.
			hooksCall: `{"0":"https://example.com/theirs","1":"` + strings.ReplaceAll(hooked, "&", "&amp;") + `","2":"` +
				address + `&token=old","3":"` + hooked + `"}`,
			"DELETE /form/251/webhooks/1": `{}`, "DELETE /form/251/webhooks/2": `{}`, "DELETE /form/251/webhooks/3": `{}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}, "251")
		if reply.GetIssue().GetKind() != 0 || len(reply.GetVerificationSettings()) != 0 {
			t.Fatalf("reply = %v", reply)
		}
		got := changes(s)
		// One of the two that carry the token is kept, and the last is removed first.
		if len(got) != 2 || got[1] > got[0] || !slices.Contains(got, "DELETE /form/251/webhooks/2") {
			t.Fatalf("changes = %v", got)
		}
		s.sent = nil
		want := []string{"DELETE /form/251/webhooks/3", "DELETE /form/251/webhooks/2", "DELETE /form/251/webhooks/1"}
		if reply := subscribe(t, executor, false, "251", nil); reply.GetIssue().GetKind() != 0 || !slices.Equal(changes(s), want) {
			t.Fatalf("off = %v after %v", reply, s.sent)
		}
		// A dropped form that is gone is no failure.
		if reply := subscribe(t, executor, false, "", nil, "999"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("gone = %v", reply)
		}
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
				if reply := subscribe(t, executor, true, tc.forms, map[string]string{"webhookToken": secret}); reply.GetIssue().GetKind() != tc.issue {
					t.Fatalf("reply = %v", reply)
				}
			})
		})
	}
	each(t, func() *service { return open(map[string]string{userCall: `{"username":"another"}`}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		if reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(s.sent) != 1 {
			t.Fatalf("another account: %v after %v", reply, s.sent)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestPastSubmissionsAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	items := []string{
		submission("624", "2023-06-28 11:00:21", "ACTIVE", answered),
		submission("625", "2023-07-01 00:00:00", "ACTIVE", answered),
		submission("626", "2023-06-28 11:00:21", "DELETED", answered),
		submission("627", "2023-06-28 11:00:21", "ACTIVE", given(map[string]string{"5": `"Morning"`})),
		submission("628", "", "ACTIVE", answered),
		submission("629", "2023-06-28 11:00:21", "ACTIVE", given(map[string]string{"2": `"laura@example.com"`, "12": `"friend@example.com"`})),
	}
	for i := len(items); i < 100; i++ {
		items = append(items, submission(strconv.Itoa(700+i), "2024-01-01 00:00:00", "ACTIVE", answered))
	}
	each(t, func() *service {
		return open(map[string]string{
			userCall: user, formCall: form, questionsCall: questions, pastCall: "[" + strings.Join(items, ",") + "]",
			"GET /form/252": plain, "GET /form/252/questions": `{}`, "GET /form/252/submissions": `[]`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		if len(first.GetOperations()) != 4 || first.GetComplete() || s.queries[2] != "limit=100&offset=0&orderby=created_at" {
			t.Fatalf("page = %v after %v", first, s.queries)
		}
		event := first.GetOperations()[0].GetEvent()
		if event.GetMessageId() != "submission:624" || event.GetEmail() != "laura@example.com" ||
			event.GetOccurredAt().GetSeconds() != 1687964421 || event.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("event = %v", event)
		}
		if got := object(t, event.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("properties = %s", got)
		}
		var skipped []string
		for _, operation := range first.GetOperations()[1:] {
			skipped = append(skipped, operation.GetSkipped().GetExternalId()+" "+operation.GetSkipped().GetReason().String())
		}
		want := []string{
			"627 SKIPPED_RECORD_REASON_INVALID", "628 SKIPPED_RECORD_REASON_INVALID", "629 SKIPPED_RECORD_REASON_UNREPRESENTABLE",
		}
		if !slices.Equal(skipped, want) {
			t.Fatalf("skipped = %v", skipped)
		}
		s.answers[pastCall] = `[]`
		second := read(t, executor, first.GetCheckpoint())
		if !strings.Contains(s.queries[len(s.queries)-1], "offset=100") || second.GetComplete() {
			t.Fatalf("query = %v", s.queries)
		}
		if last := read(t, executor, second.GetCheckpoint()); !last.GetComplete() || s.sent[len(s.sent)-1] != "GET /form/252/submissions" {
			t.Fatalf("last = %v after %v", last, s.sent)
		}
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
			s := open(map[string]string{formCall: form, questionsCall: questions})
			s.status[pastCall] = status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			// A refused form asks whose the key is.
			calls := 3
			if status == http.StatusUnauthorized {
				calls = 4
			}
			page := read(t, executor, nil)
			if page.GetIssue().GetKind() != issue || len(page.GetCheckpoint()) != 0 || len(s.sent) != calls {
				t.Fatalf("%d: page = %v after %v", status, page, s.sent)
			}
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
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
					t.Fatalf("report = %v", report)
				}
				if reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
					t.Fatalf("reply = %v", reply)
				}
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
		if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(reply.GetVerificationSettings()) != 0 ||
			!slices.Equal(changes(s), []string{makeCall, "POST /form/252/webhooks"}) {
			t.Fatalf("on = %v after %v", reply, s.sent)
		}
		// A dropped one counts as gone.
		if reply := subscribe(t, executor, true, "251", map[string]string{"webhookToken": secret}, "251,999"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("dropped = %v", reply)
		}
		if reply := subscribe(t, executor, false, "251,999,252", nil); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("off = %v", reply)
		}
		if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestASubmissionWithNoAnswersDoesNotFailItsPage(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			userCall: user, formCall: form, questionsCall: questions,
			pastCall: "[" + submission("624", "2023-06-28 11:00:21", "ACTIVE", `[]`) + "]",
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		page := read(t, executor, nil)
		if page.GetIssue().GetKind() != 0 || len(page.GetOperations()) != 1 ||
			page.GetOperations()[0].GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestNoAnswerOfAHIPAAAccountIsAProperty(t *testing.T) {
	each(t, func() *service {
		s := open(live(answered))
		s.answers[pastCall] = "[" + submission("624", "2023-06-28 11:00:21", "ACTIVE", answered) + "]"
		s.host = "hipaa-api.jotform.com"
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		const want = `{"formId":"251","formTitle":"Workshop registration","responseId":"624"}`
		hipaa := map[string]string{"apiKey": key, "region": "hipaa"}
		reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account:   &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: "hipaa:workshop", Access: integrations.ByCredentials(hipaa)},
			Reference: reference(t, executor),
		})
		if err != nil || len(reply.GetOperations().GetItems()) != 2 {
			t.Fatalf("reply = %v, %v", reply, err)
		}
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: jotform.SettingsVersion, Id: "hipaa:workshop", Access: integrations.ByCredentials(hipaa)}, StreamId: "submissions",
			SyncMode: "backfill", Parameters: map[string]string{"formIds": "251"},
		})
		if err != nil || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v, %v", page, err)
		}
		for _, track := range []*v1.EventSourceTrack{reply.GetOperations().GetItems()[1].GetTrack(), page.GetOperations()[0].GetEvent().GetTrack()} {
			if got := object(t, track.GetPropertiesJson()); got != want {
				t.Errorf("properties = %s", got)
			}
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(jotform.New(&http.Client{Transport: open(map[string]string{userCall: user, "GET /user/forms": `[]`})})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, jotform.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: jotform.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsSubmissionsIsNotTheEnd(t *testing.T) {
	for body, more := range map[string]bool{`{"responseCode":200,"content":[]}`: true, `{"responseCode":200}`: false, `{"responseCode":200,"content":null}`: false} {
		each(t, func() *service {
			s := open(map[string]string{formCall: form, questionsCall: questions})
			s.raw = map[string]string{pastCall: body}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			// An empty form is done, and the read goes on to the next one.
			if page := read(t, executor, nil); (len(page.GetCheckpoint()) != 0) != more || (page.GetIssue() == nil) != more {
				t.Errorf("%s: page = %v", body, page)
			}
		})
	}
}
