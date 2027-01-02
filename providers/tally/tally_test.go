package tally_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/getsphericon/integrations/providers/tally"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secret  = "a-long-random-secret"
	address = "https://app.example.com/hooks/example"
)

var credentials = map[string]string{"apiKey": "tly-example-key"}

// service answers "METHOD /path" and keeps the requests it was sent.
type service struct {
	answers map[string]string
	status  map[string]int
	mutex   sync.Mutex
	sent    []string
	bodies  map[string]string
	queries map[string]url.Values
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.tally.so" || req.Header.Get("Authorization") != "Bearer tly-example-key" {
		return nil, fmt.Errorf("unexpected host or key")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + req.URL.Path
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
		status, answer = set, `{"message":"private-value"}`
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
			require.NoError(t, registry.Register(tally.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func check(t *testing.T, executor integrations.Executor) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

const user = `{"id":"mVGEg3","organizationId":"atL65s","email":"owner@example.com"}`

func TestConnectionIsNamedByTheOrganization(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /users/me": user, "GET /forms": `{"items":[],"hasMore":false}`})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		report := check(t, executor)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		assert.Equal(t, "atL65s", report.GetAccountId())
		require.NotEmpty(t, report.GetSubscriptionTopics())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetSubscriptionTopics()[0].GetAvailability())
	})
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	each(t, func() *service {
		s := open(nil)
		s.status["GET /users/me"] = http.StatusNotFound
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor)
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, report.GetAccess())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, report.GetIssue().GetKind())
		assert.Equal(t, []string{"GET /users/me"}, s.sent)
	})
}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func question(key, label, kind string, value any) object {
	return object{"key": key, "label": label, "type": kind, "value": value}
}

func choice(key, label, kind string, value any) object {
	asked := question(key, label, kind, value)
	asked["options"] = list{object{"id": "o1", "text": "London"}, object{"id": "o2", "text": "Sydney"}}
	return asked
}

var (
	emailQuestion = question("question_email", "Your email", "INPUT_EMAIL", "laura@example.com")
	// The fields follow the example event of Tally's help page.
	everyQuestion = []object{
		emailQuestion,
		question("question_text", "Name", "INPUT_TEXT", "private-value"),
		question("question_long", "Tell us more", "TEXTAREA", "private-value"),
		question("question_link", "Website", "INPUT_LINK", "private-value"),
		question("question_hidden", "email", "HIDDEN_FIELDS", "private-value"),
		question("question_calculated", "Total", "CALCULATED_FIELDS", "private-value"),
		question("question_file", "File", "FILE_UPLOAD", list{object{"name": "private-value"}}),
		question("question_pay", "Payment (email)", "PAYMENT", "private-value"),
		question("question_number", "Rating", "INPUT_NUMBER", 10),
		question("question_rating", "Rating", "RATING", 4),
		question("question_date", "Date", "INPUT_DATE", "2023-06-28"),
		question("question_phone", "Phone", "INPUT_PHONE_NUMBER", "+32 491 22 33 44"),
		choice("question_city", "Favorite city", "MULTIPLE_CHOICE", list{"o2"}),
		choice("question_cities", "Cities", "CHECKBOXES", list{"o1", "o2", "private-value"}),
		question("question_cities_o1", "Cities (London)", "CHECKBOXES", true),
		choice("question_typed", "Other city", "DROPDOWN", list{"private-value"}),
		choice("question_skipped", "Skipped", "MULTI_SELECT", nil),
	}
)

func payload(questions ...object) string {
	return jsontest.Of(object{
		"eventId": "a4cb511e", "eventType": "FORM_RESPONSE", "createdAt": "2023-06-28T15:00:21.889Z",
		"data": object{
			"responseId": "2wgx4n", "submissionId": "2wgx4n", "respondentId": "dwQKYm", "formId": "VwbNEw", "formName": "Contact",
			"createdAt": "2023-06-28T15:00:21.000Z", "submissionPdfUrl": "https://api.tally.so/private-value", "fields": questions,
		},
	})
}

func signed(body string) *v1.VerifyCallbackRequest { return signedWith(body, secret) }

func signedWith(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
	mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Tally-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
	}
}

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return reply
}

const (
	messageID  = "response:VwbNEw:2wgx4n"
	properties = `{"answers":{"Cities":["London","Sydney"],"Date":"2023-06-28","Favorite city":"Sydney","Rating":10,"Rating (2)":4},
		"formId":"VwbNEw","formTitle":"Contact","responseId":"2wgx4n"}`
)

func TestAResponseIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := callback(t, executor, signed(payload(everyQuestion...)))
		events := reply.GetBusinessEvents()
		require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
		require.Len(t, events.GetOperations(), 2)
		assert.Empty(t, s.sent)
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		assert.Equal(t, messageID, events.GetDeliveryId())
		for _, operation := range events.GetOperations() {
			assert.Equal(t, messageID, operation.GetMessageId())
			assert.Empty(t, operation.GetUserId())
		}
		assert.Equal(t, "laura@example.com", track.GetEmail())
		assert.Equal(t, int64(1687964421), track.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Form Submitted", track.GetTrack().GetAction())
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"laura@example.com","phone":"+32491223344"}`)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), properties)
		// Tally signs no time: a repeated delivery is the same delivery.
		again := callback(t, executor, signed(payload(everyQuestion...)))
		assert.Equal(t, messageID, again.GetBusinessEvents().GetDeliveryId())
	})
}

func TestAnswersPastTheBoundAreOmitted(t *testing.T) {
	questions := []object{emailQuestion}
	for i := range 51 {
		questions = append(questions, question("question_"+strconv.Itoa(i), "Number "+strconv.Itoa(i), "INPUT_NUMBER", 1))
	}
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		track := callback(t, executor, signed(payload(questions...))).GetBusinessEvents().GetOperations()[1].GetTrack()
		var got struct {
			AnswersOmitted bool
			Answers        map[string]any
		}
		require.NoError(t, json.Unmarshal(track.GetPropertiesJson(), &got))
		assert.True(t, got.AnswersOmitted)
		assert.Contains(t, got.Answers, "Number 0")
		assert.NotContains(t, got.Answers, "Number 50")
	})
}

func TestAResponseThatNamesNoOnePersonIsIgnored(t *testing.T) {
	friend := question("question_friend", "A friend's email", "INPUT_EMAIL", "friend@example.com")
	for name, body := range map[string]string{
		"two email questions, one answered": payload(emailQuestion, question("question_friend", "Friend", "INPUT_EMAIL", nil)),
		"two email questions":               payload(emailQuestion, friend),
		"an email in a hidden field only":   payload(question("question_hidden", "email", "HIDDEN_FIELDS", "laura@example.com")),
		"no answer to the email question":   payload(question("question_email", "Your email", "INPUT_EMAIL", nil)),
		"no submission time":                jsontest.Edit(t, payload(emailQuestion), jsontest.Remove("/data/createdAt")),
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
	body := payload(emailQuestion)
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
		"not JSON":    {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":      {signed(`{"eventType":"FORM_RESPONSE","data":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"other event": {signed(`{"eventType":"FORM_DELETED"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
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
				req := signedWith(payload(emailQuestion), "")
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, forms string, earlier ...string) *v1.TopicSubscriptionResponse {
	t.Helper()
	var previous []*v1.TopicParameters
	for _, ids := range earlier {
		previous = append(previous, &v1.TopicParameters{Values: map[string]string{"formIds": ids}})
	}
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Id: "atL65s", Access: integrations.ByCredentials(credentials)}, TopicId: "responses",
		Url: address, Active: active, Parameters: map[string]string{"formIds": forms},
		VerificationSettings: map[string]string{"webhookSecret": secret}, PreviousParameters: previous,
	})
	require.NoError(t, err)
	return reply
}

func hooks(entries ...object) string {
	return jsontest.Of(object{"page": 1, "limit": 100, "hasMore": false, "webhooks": append([]object{}, entries...)})
}

func hook(id, form, to string) object {
	return object{"id": id, "formId": form, "url": to, "signingSecret": "********"}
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

func TestASubscriptionCreatesAWebhookWithTheSecret(t *testing.T) {
	each(t, func() *service {
		// Another's webhook on the form is left alone.
		return open(map[string]string{
			"GET /webhooks": hooks(hook("theirs", "aaa", "https://example.com/theirs")), "POST /webhooks": `{"id":"new"}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		require.Nil(t, subscribe(t, executor, true, "aaa").GetIssue())
		require.Equal(t, []string{"POST /webhooks"}, changes(s))
		assert.Equal(t, "aaa", s.queries["GET /webhooks"].Get("formId"))
		jsontest.Same(t, []byte(s.bodies["POST /webhooks"]), jsontest.Of(object{
			"eventTypes": list{"FORM_RESPONSE"}, "formId": "aaa", "signingSecret": secret, "url": address,
		}))
	})
}

func TestARepeatedSubscriptionUpdatesTheWebhookAndKeepsOne(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks":         hooks(hook("first", "aaa", address), hook("second", "aaa", address)),
			"PATCH /webhooks/first": ``, "DELETE /webhooks/second": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		require.Nil(t, subscribe(t, executor, true, "aaa", "aaa").GetIssue())
		require.Equal(t, []string{"PATCH /webhooks/first", "DELETE /webhooks/second"}, changes(s))
		jsontest.Same(t, []byte(s.bodies["PATCH /webhooks/first"]), jsontest.Of(object{
			"eventTypes": list{"FORM_RESPONSE"}, "isEnabled": true, "signingSecret": secret, "url": address,
		}))
	})
}

func TestDroppedFormsAndAnInactiveTopicLoseTheirWebhooks(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks": hooks(hook("h", "bbb", address), hook("i", "ccc", address), hook("kept", "ddd", address),
				hook("theirs", "bbb", "https://example.com/theirs")),
			"DELETE /webhooks/h": ``, "DELETE /webhooks/i": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		// A dropped form with no webhook, as one that is gone, is success.
		require.Nil(t, subscribe(t, executor, false, "", "bbb,ccc,gone").GetIssue())
		// One list serves every form.
		assert.Equal(t, []string{"GET /webhooks", "DELETE /webhooks/i", "DELETE /webhooks/h"}, s.sent)
		assert.NotContains(t, s.queries["GET /webhooks"], "formId")
		// A webhook already gone is success.
		s.status["DELETE /webhooks/h"] = http.StatusNotFound
		require.Nil(t, subscribe(t, executor, false, "bbb").GetIssue())
	})
}

func TestAListThatCannotBeReadIsNoRemoval(t *testing.T) {
	each(t, func() *service {
		s := open(nil)
		s.status["GET /webhooks"] = http.StatusNotFound
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		// The list of every form's webhooks names no form that could be gone.
		reply := subscribe(t, executor, false, "bbb")
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, reply.GetIssue().GetKind())
	})
}

func TestAListThatDoesNotAdvanceIsNoFullRemoval(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks":      jsontest.Of(object{"hasMore": true, "webhooks": list{hook("h", "bbb", address)}}),
			"DELETE /webhooks/h": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, false, "bbb")
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, reply.GetIssue().GetKind())
		assert.Equal(t, "2", s.queries["GET /webhooks"].Get("page"))
		assert.Contains(t, s.sent, "DELETE /webhooks/h")
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		forms, call string
		status      int
		issue       v1.IssueKind
	}{
		"no forms named": {"", "", 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a form gone":    {"aaa", "GET /webhooks", http.StatusNotFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a wrong key":    {"aaa", "GET /webhooks", http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"not allowed":    {"aaa", "POST /webhooks", http.StatusForbidden, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":      {"aaa", "POST /webhooks", http.StatusTooManyRequests, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{"GET /webhooks": hooks()})
				if tc.status != 0 {
					s.status[tc.call] = tc.status
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := subscribe(t, executor, true, tc.forms)
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
			})
		})
	}
}

const form = `{"id":"VwbNEw","name":"Contact","blocks":[
	{"uuid":"o1","type":"DROPDOWN_OPTION","payload":{"text":"London"}},
	{"uuid":"o2","type":"DROPDOWN_OPTION","payload":{"text":"Sydney"}},
	{"uuid":"o3","type":"DROPDOWN_OPTION","payload":{"text":"Other","isOtherOption":true}},
	{"uuid":"t","type":"TITLE","payload":{"html":"Favorite city"}}]}`

const questions = `[{"id":"e","type":"INPUT_EMAIL","title":"Your email"},{"id":"n","type":"INPUT_TEXT","title":"Name"},
	{"id":"c","type":"MULTIPLE_CHOICE","title":"Favorite city"},{"id":"m","type":"CHECKBOX","title":"Cities"},
	{"id":"d","type":"DROPDOWN_OPTION","title":"Other city"},{"id":"gone","type":"INPUT_EMAIL","title":"Old","isDeleted":true},
	{"id":"r","type":"RATING","title":"Rating"}]`

func submission(id, submitted string, completed bool, responses ...object) object {
	return object{"id": id, "formId": "VwbNEw", "isCompleted": completed, "submittedAt": submitted, "responses": responses}
}

func given(question string, answer any) object {
	return object{"questionId": question, "answer": answer}
}

var past = []object{
	given("e", "laura@example.com"), given("n", "private-value"), given("c", list{"o2"}), given("m", list{"London", "Sydney"}),
	given("d", list{"private-value"}), given("r", 4),
}

func submissions(more bool, items ...object) string {
	return jsontest.Of(object{
		"page": 1, "limit": 100, "hasMore": more, "questions": json.RawMessage(questions), "submissions": append([]object{}, items...),
	})
}

func read(t *testing.T, executor integrations.Executor, before string, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Id: "atL65s", Access: integrations.ByCredentials(credentials)}, StreamId: "responses",
		SyncMode: "backfill", Parameters: map[string]string{"formIds": "VwbNEw,plain"}, Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: before},
	})
	require.NoError(t, err)
	return page
}

func TestPastResponsesAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/plain": `{"id":"plain","name":"Plain"}`, "GET /forms/plain/submissions": submissions(false),
			"GET /forms/VwbNEw/submissions": submissions(true,
				submission("2wgx4n", "2023-06-28T15:00:21.000Z", true, past...),
				submission("atBound", "2023-07-01T00:00:00.000Z", true, past...),
				submission("partial", "2023-06-28T15:00:21.000Z", false, past...)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		const before, listing = "2023-07-01T00:00:00Z", "GET /forms/VwbNEw/submissions"
		first := read(t, executor, before, nil)
		require.Len(t, first.GetOperations(), 1)
		assert.False(t, first.GetComplete())
		event := first.GetOperations()[0].GetEvent()
		assert.Equal(t, messageID, event.GetMessageId())
		assert.Equal(t, "laura@example.com", event.GetEmail())
		assert.Equal(t, int64(1687964421), event.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Form Submitted", event.GetTrack().GetAction())
		assert.Nil(t, event.GetTrack().GetConsentSubmission())
		jsontest.Same(t, event.GetTrack().GetPropertiesJson(), `{"answers":{"Cities":["London","Sydney"],"Favorite city":"Sydney","Rating":4},
			"formId":"VwbNEw","formTitle":"Contact","responseId":"2wgx4n"}`)
		assert.Equal(t, url.Values{
			"endDate": {"2023-07-01T00:00:00Z"}, "filter": {"completed"}, "limit": {"100"}, "page": {"1"},
		}, s.queries[listing])
		second := read(t, executor, before, first.GetCheckpoint())
		assert.Equal(t, "2", s.queries[listing].Get("page"))
		assert.False(t, second.GetComplete())
		s.answers[listing] = submissions(false)
		third := read(t, executor, before, second.GetCheckpoint())
		last := read(t, executor, before, third.GetCheckpoint())
		assert.False(t, third.GetComplete())
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetOperations())
		assert.Equal(t, "1", s.queries["GET /forms/plain/submissions"].Get("page"))
	})
}

func TestABoundWithAFractionLosesNoResponseBeforeIt(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/VwbNEw/submissions": submissions(false,
				submission("before", "2023-07-01T00:00:00.500Z", true, past...),
				submission("atBound", "2023-07-01T00:00:00.900Z", true, past...)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		page := read(t, executor, "2023-07-01T00:00:00.9Z", nil)
		assert.Equal(t, "2023-07-01T00:00:01Z", s.queries["GET /forms/VwbNEw/submissions"].Get("endDate"))
		require.Len(t, page.GetOperations(), 1)
		assert.Equal(t, "response:VwbNEw:before", page.GetOperations()[0].GetEvent().GetMessageId())
	})
}

func TestAnImportWithoutABoundKeepsOneForItsPages(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/VwbNEw/submissions": submissions(true, submission("2wgx4n", "2023-06-28T15:00:21.000Z", true, past...)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, "", nil)
		end := s.queries["GET /forms/VwbNEw/submissions"].Get("endDate")
		var checkpoint struct{ E string }
		require.NoError(t, json.Unmarshal(first.GetCheckpoint(), &checkpoint))
		require.NotEmpty(t, end)
		assert.Equal(t, end, checkpoint.E)
		read(t, executor, "", []byte(`{"f":"VwbNEw","p":2,"e":"2024-01-01T00:00:00Z"}`))
		assert.Equal(t, "2024-01-01T00:00:00Z", s.queries["GET /forms/VwbNEw/submissions"].Get("endDate"))
	})
}

func TestAResponseNoEventCanBeMadeOfIsNamedAsSkipped(t *testing.T) {
	two := jsontest.Of(object{
		"hasMore":     false,
		"questions":   list{object{"id": "e", "type": "INPUT_EMAIL", "title": "A"}, object{"id": "f", "type": "INPUT_EMAIL", "title": "B"}},
		"submissions": list{submission("two", "2023-06-28T15:00:21.000Z", true, given("e", "laura@example.com"))},
	})
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/plain": `{"id":"plain","name":"Plain"}`, "GET /forms/plain/submissions": two,
			"GET /forms/VwbNEw/submissions": submissions(false,
				submission("nameless", "2023-06-28T15:00:21.000Z", true, given("r", 1)),
				submission("undated", "", true, past...)),
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, "2023-07-01T00:00:00Z", nil)
		var got []string
		for _, operation := range append(first.GetOperations(), read(t, executor, "2023-07-01T00:00:00Z", first.GetCheckpoint()).GetOperations()...) {
			got = append(got, operation.GetSkipped().GetExternalId()+" "+operation.GetSkipped().GetReason().String())
		}
		assert.Equal(t, []string{
			"nameless SKIPPED_RECORD_REASON_INVALID", "undated SKIPPED_RECORD_REASON_INVALID", "two SKIPPED_RECORD_REASON_UNREPRESENTABLE",
		}, got)
	})
}

func TestARefusedImportSaysWhy(t *testing.T) {
	// A form that is gone is one the Member named.
	each(t, func() *service {
		s := open(map[string]string{"GET /forms/VwbNEw": form})
		s.status["GET /forms/VwbNEw/submissions"] = http.StatusNotFound
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		page := read(t, executor, "", nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, page.GetIssue().GetKind())
		assert.Empty(t, page.GetCheckpoint())
		assert.Len(t, s.sent, 2)
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(tally.New(&http.Client{Transport: open(map[string]string{"GET /users/me": user, "GET /forms": `{"items":[],"hasMore":false}`})})))
	integrationstest.SettingsVersions(t, registry, tally.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: tally.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

// The list may be left out when it is empty, so the paging tells a page from another answer.
func TestAPageWithoutItsPagingIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {submissions(false), v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /forms/VwbNEw": form, "GET /forms/VwbNEw/submissions": test.body})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				page := read(t, executor, "", nil)
				// Another form of the import follows an empty one.
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, len(page.GetCheckpoint()) != 0)
			})
		})
	}
}
