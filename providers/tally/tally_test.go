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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/tally"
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
			registry := integrations.NewRegistry()
			if err := registry.Register(tally.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Credentials: credentials,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

const user = `{"id":"mVGEg3","organizationId":"atL65s","email":"owner@example.com"}`

func TestConnectionIsNamedByTheOrganization(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /users/me": user, "GET /forms": `{"items":[]}`})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		report := check(t, executor)
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != "atL65s" ||
			report.GetSubscriptionTopics()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatalf("report = %v", report)
		}
	})
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		status int
		state  v1.CheckState
		issue  v1.IssueKind
	}{
		{http.StatusUnauthorized, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{http.StatusForbidden, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{http.StatusNotFound, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{http.StatusTooManyRequests, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
		{http.StatusBadGateway, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{http.StatusFound, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status["GET /users/me"] = tc.status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			report := check(t, executor)
			if report.GetAccess() != tc.state || report.GetIssue().GetKind() != tc.issue || len(s.sent) != 1 {
				t.Fatalf("%d: report = %v after %v", tc.status, report, s.sent)
			}
		})
	}
}

func TestAnAnswerThatIsNotJSONIsAnErrorThatSaysNothingOfIt(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /users/me": "private-value"})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		_, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Credentials: credentials,
		})
		if err == nil || strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "tly-") {
			t.Fatalf("error = %v", err)
		}
	})
}

func question(key, label, kind, value string) string {
	return `{"key":"` + key + `","label":"` + label + `","type":"` + kind + `","value":` + value + `}`
}

const choices = `,"options":[{"id":"o1","text":"London"},{"id":"o2","text":"Sydney"}]}`

func choice(key, label, kind, value string) string {
	return strings.TrimSuffix(question(key, label, kind, value), "}") + choices
}

var (
	emailQuestion = question("question_email", "Your email", "INPUT_EMAIL", `"laura@example.com"`)
	// The fields follow the example event of Tally's help page.
	everyQuestion = []string{
		emailQuestion,
		question("question_text", "Name", "INPUT_TEXT", `"private-value"`),
		question("question_long", "Tell us more", "TEXTAREA", `"private-value"`),
		question("question_link", "Website", "INPUT_LINK", `"private-value"`),
		question("question_hidden", "email", "HIDDEN_FIELDS", `"private-value"`),
		question("question_calculated", "Total", "CALCULATED_FIELDS", `"private-value"`),
		question("question_file", "File", "FILE_UPLOAD", `[{"name":"private-value"}]`),
		question("question_pay", "Payment (email)", "PAYMENT", `"private-value"`),
		question("question_number", "Rating", "INPUT_NUMBER", `10`),
		question("question_rating", "Rating", "RATING", `4`),
		question("question_date", "Date", "INPUT_DATE", `"2023-06-28"`),
		question("question_phone", "Phone", "INPUT_PHONE_NUMBER", `"+32 491 22 33 44"`),
		choice("question_city", "Favorite city", "MULTIPLE_CHOICE", `["o2"]`),
		choice("question_cities", "Cities", "CHECKBOXES", `["o1","o2","private-value"]`),
		question("question_cities_o1", "Cities (London)", "CHECKBOXES", `true`),
		choice("question_typed", "Other city", "DROPDOWN", `["private-value"]`),
		choice("question_skipped", "Skipped", "MULTI_SELECT", `null`),
	}
)

func payload(questions ...string) string {
	return `{"eventId":"a4cb511e","eventType":"FORM_RESPONSE","createdAt":"2023-06-28T15:00:21.889Z","data":{
		"responseId":"2wgx4n","submissionId":"2wgx4n","respondentId":"dwQKYm","formId":"VwbNEw","formName":"Contact",
		"createdAt":"2023-06-28T15:00:21.000Z","submissionPdfUrl":"https://api.tally.so/private-value",
		"fields":[` + strings.Join(questions, ",") + `]}}`
}

func signed(body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Tally-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}}},
	}
}

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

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

const (
	messageID  = "response:VwbNEw:2wgx4n"
	properties = `{"answers":{"Cities":["London","Sydney"],"Date":"2023-06-28","Favorite city":"Sydney","Rating":10,"Rating (2)":4},` +
		`"formId":"VwbNEw","formTitle":"Contact","responseId":"2wgx4n"}`
)

func TestAResponseIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := callback(t, executor, signed(payload(everyQuestion...)))
		events := reply.GetBusinessEvents()
		if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(events.GetOperations()) != 2 || len(s.sent) != 0 {
			t.Fatalf("reply = %v", reply)
		}
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		if events.GetDeliveryId() != messageID || identify.GetMessageId() != messageID || track.GetMessageId() != messageID ||
			identify.GetUserId() != "" || track.GetUserId() != "" || track.GetEmail() != "laura@example.com" ||
			track.GetOccurredAt().GetSeconds() != 1687964421 || track.GetTrack().GetAction() != "Form Submitted" ||
			track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("events = %v", events)
		}
		if got, want := object(t, identify.GetIdentify().GetTraitsJson()), `{"email":"laura@example.com","phone":"+32491223344"}`; got != want {
			t.Errorf("traits = %s", got)
		}
		if got := object(t, track.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("properties = %s", got)
		}
		// Tally signs no time: a repeated delivery is the same delivery.
		if again := callback(t, executor, signed(payload(everyQuestion...))); again.GetBusinessEvents().GetDeliveryId() != messageID {
			t.Fatalf("retry = %v", again)
		}
	})
}

func TestAnswersPastTheBoundAreOmitted(t *testing.T) {
	questions := []string{emailQuestion}
	for i := range 51 {
		questions = append(questions, question("question_"+strconv.Itoa(i), "Number "+strconv.Itoa(i), "INPUT_NUMBER", "1"))
	}
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		track := callback(t, executor, signed(payload(questions...))).GetBusinessEvents().GetOperations()[1].GetTrack()
		if got := string(track.GetPropertiesJson()); !strings.Contains(got, `"answersOmitted":true`) || strings.Contains(got, `"Number 50"`) {
			t.Fatalf("properties = %s", got)
		}
	})
}

func TestAResponseThatNamesNoOnePersonIsIgnored(t *testing.T) {
	friend := question("question_friend", "A friend's email", "INPUT_EMAIL", `"friend@example.com"`)
	for name, body := range map[string]string{
		"two email questions, one answered": payload(emailQuestion, question("question_friend", "Friend", "INPUT_EMAIL", "null")),
		"two email questions":               payload(emailQuestion, friend),
		"an email in a hidden field only":   payload(question("question_hidden", "email", "HIDDEN_FIELDS", `"laura@example.com"`)),
		"no answer to the email question":   payload(question("question_email", "Your email", "INPUT_EMAIL", "null")),
		"no submission time":                strings.ReplaceAll(payload(emailQuestion), `"createdAt":"2023-06-28T15:00:21.000Z",`, ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				events := callback(t, executor, signed(body)).GetBusinessEvents()
				if len(events.GetOperations()) != 1 || events.GetOperations()[0].GetIgnore().GetReason() == "" || events.GetDeliveryId() == "" {
					t.Fatalf("events = %v", events)
				}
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
	unconfigured := signed(body)
	unconfigured.Settings = nil
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"forged":      {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":    {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no secret":   {unconfigured, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":    {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":      {signed(`{"eventType":"FORM_RESPONSE","data":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"other event": {signed(`{"eventType":"FORM_DELETED"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				if reply := callback(t, executor, tc.request); reply.GetOutcome() != tc.outcome || reply.GetBusinessEvents() != nil {
					t.Fatalf("reply = %v", reply)
				}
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
	reply, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, AccountId: "atL65s", TopicId: "responses",
		Url: address, Active: active, Parameters: map[string]string{"formIds": forms}, Credentials: credentials,
		VerificationSettings: map[string]string{"webhookSecret": secret}, PreviousParameters: previous,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func hooks(entries ...string) string {
	return `{"page":1,"limit":100,"hasMore":false,"webhooks":[` + strings.Join(entries, ",") + `]}`
}

func hook(id, form, to string) string {
	return `{"id":"` + id + `","formId":"` + form + `","url":"` + to + `","signingSecret":"********"}`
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
		if reply := subscribe(t, executor, true, "aaa"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		if got := changes(s); !slices.Equal(got, []string{"POST /webhooks"}) || s.queries["GET /webhooks"].Get("formId") != "aaa" {
			t.Fatalf("changes = %v", got)
		}
		want := `{"eventTypes":["FORM_RESPONSE"],"formId":"aaa","signingSecret":"` + secret + `","url":"` + address + `"}`
		if got := s.bodies["POST /webhooks"]; got != want {
			t.Errorf("body = %s", got)
		}
	})
}

func TestARepeatedSubscriptionUpdatesTheWebhookAndKeepsOne(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks":         hooks(hook("first", "aaa", address), hook("second", "aaa", address)),
			"PATCH /webhooks/first": ``, "DELETE /webhooks/second": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		if reply := subscribe(t, executor, true, "aaa", "aaa"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		if got := changes(s); !slices.Equal(got, []string{"PATCH /webhooks/first", "DELETE /webhooks/second"}) {
			t.Fatalf("changes = %v", got)
		}
		want := `{"eventTypes":["FORM_RESPONSE"],"isEnabled":true,"signingSecret":"` + secret + `","url":"` + address + `"}`
		if got := s.bodies["PATCH /webhooks/first"]; got != want {
			t.Errorf("body = %s", got)
		}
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
		if reply := subscribe(t, executor, false, "", "bbb,ccc,gone"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		// One list serves every form.
		if want := []string{"GET /webhooks", "DELETE /webhooks/h", "DELETE /webhooks/i"}; !slices.Equal(s.sent, want) ||
			s.queries["GET /webhooks"].Has("formId") {
			t.Fatalf("sent = %v", s.sent)
		}
		// A webhook already gone is success.
		s.status["DELETE /webhooks/h"] = http.StatusNotFound
		if reply := subscribe(t, executor, false, "bbb"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
	})
}

func TestAListThatCannotBeReadIsNoRemoval(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		http.StatusBadRequest:      v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusPaymentRequired: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusNotFound:        v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusBadGateway:      v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *service {
			s := open(nil)
			s.status["GET /webhooks"] = status
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			if reply := subscribe(t, executor, false, "bbb"); reply.GetIssue().GetKind() != issue {
				t.Fatalf("%d: reply = %v", status, reply)
			}
		})
	}
}

func TestAListWithoutAnEndIsNoFullRemoval(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /webhooks":      `{"hasMore":true,"webhooks":[` + hook("h", "bbb", address) + `]}`,
			"DELETE /webhooks/h": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, false, "bbb")
		if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || s.queries["GET /webhooks"].Get("page") != "10" ||
			!slices.Contains(s.sent, "DELETE /webhooks/h") {
			t.Fatalf("reply = %v after %v", reply, s.sent)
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
				if reply := subscribe(t, executor, true, tc.forms); reply.GetIssue().GetKind() != tc.issue {
					t.Fatalf("reply = %v", reply)
				}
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

func submission(id, submitted string, completed bool, responses string) string {
	return `{"id":"` + id + `","formId":"VwbNEw","isCompleted":` + strconv.FormatBool(completed) + `,"submittedAt":"` + submitted +
		`","responses":[` + responses + `]}`
}

func given(question, answer string) string {
	return `{"questionId":"` + question + `","answer":` + answer + `}`
}

var past = strings.Join([]string{
	given("e", `"laura@example.com"`), given("n", `"private-value"`), given("c", `["o2"]`), given("m", `["London","Sydney"]`),
	given("d", `["private-value"]`), given("r", `4`),
}, ",")

func submissions(more bool, items ...string) string {
	return `{"page":1,"limit":100,"hasMore":` + strconv.FormatBool(more) + `,"questions":` + questions +
		`,"submissions":[` + strings.Join(items, ",") + `]}`
}

func read(t *testing.T, executor integrations.Executor, before string, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: tally.ID, SettingsVersion: tally.SettingsVersion, AccountId: "atL65s", StreamId: "responses",
		SyncMode: "backfill", Credentials: credentials, Parameters: map[string]string{"formIds": "VwbNEw,plain"}, Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: before},
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestPastResponsesAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/plain": `{"name":"Plain"}`, "GET /forms/plain/submissions": submissions(false),
			"GET /forms/VwbNEw/submissions": submissions(true,
				submission("2wgx4n", "2023-06-28T15:00:21.000Z", true, past),
				submission("atBound", "2023-07-01T00:00:00.000Z", true, past),
				submission("partial", "2023-06-28T15:00:21.000Z", false, past)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		const before, listing = "2023-07-01T00:00:00Z", "GET /forms/VwbNEw/submissions"
		first := read(t, executor, before, nil)
		if len(first.GetOperations()) != 1 || first.GetComplete() {
			t.Fatalf("page = %v", first)
		}
		event := first.GetOperations()[0].GetEvent()
		if event.GetMessageId() != messageID || event.GetEmail() != "laura@example.com" || event.GetOccurredAt().GetSeconds() != 1687964421 ||
			event.GetTrack().GetAction() != "Form Submitted" || event.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("event = %v", event)
		}
		want := `{"answers":{"Cities":["London","Sydney"],"Favorite city":"Sydney","Rating":4},` +
			`"formId":"VwbNEw","formTitle":"Contact","responseId":"2wgx4n"}`
		if got := object(t, event.GetTrack().GetPropertiesJson()); got != want {
			t.Errorf("properties = %s", got)
		}
		if got := s.queries[listing].Encode(); got != "endDate=2023-07-01T00%3A00%3A00Z&filter=completed&limit=100&page=1" {
			t.Errorf("query = %s", got)
		}
		second := read(t, executor, before, first.GetCheckpoint())
		if s.queries[listing].Get("page") != "2" || second.GetComplete() {
			t.Fatalf("query = %v", s.queries[listing])
		}
		s.answers[listing] = submissions(false)
		third := read(t, executor, before, second.GetCheckpoint())
		last := read(t, executor, before, third.GetCheckpoint())
		if third.GetComplete() || !last.GetComplete() || len(last.GetOperations()) != 0 || s.queries["GET /forms/plain/submissions"].Get("page") != "1" {
			t.Fatalf("third = %v, last = %v", third, last)
		}
	})
}

func TestABoundWithAFractionLosesNoResponseBeforeIt(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/VwbNEw/submissions": submissions(false,
				submission("before", "2023-07-01T00:00:00.500Z", true, past),
				submission("atBound", "2023-07-01T00:00:00.900Z", true, past)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		page := read(t, executor, "2023-07-01T00:00:00.9Z", nil)
		if got := s.queries["GET /forms/VwbNEw/submissions"].Get("endDate"); got != "2023-07-01T00:00:01Z" {
			t.Errorf("endDate = %s", got)
		}
		if len(page.GetOperations()) != 1 || page.GetOperations()[0].GetEvent().GetMessageId() != "response:VwbNEw:before" {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestAnImportWithoutABoundKeepsOneForItsPages(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/VwbNEw/submissions": submissions(true, submission("2wgx4n", "2023-06-28T15:00:21.000Z", true, past)),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, "", nil)
		end := s.queries["GET /forms/VwbNEw/submissions"].Get("endDate")
		var checkpoint struct{ E string }
		if json.Unmarshal(first.GetCheckpoint(), &checkpoint) != nil || end == "" || checkpoint.E != end {
			t.Fatalf("end = %q, checkpoint = %s", end, first.GetCheckpoint())
		}
		read(t, executor, "", []byte(`{"f":"VwbNEw","p":2,"e":"2024-01-01T00:00:00Z"}`))
		if got := s.queries["GET /forms/VwbNEw/submissions"].Get("endDate"); got != "2024-01-01T00:00:00Z" {
			t.Fatalf("end = %q", got)
		}
	})
}

func TestAResponseNoEventCanBeMadeOfIsNamedAsSkipped(t *testing.T) {
	two := `{"hasMore":false,"questions":[{"id":"e","type":"INPUT_EMAIL","title":"A"},{"id":"f","type":"INPUT_EMAIL","title":"B"}],
		"submissions":[` + submission("two", "2023-06-28T15:00:21.000Z", true, given("e", `"laura@example.com"`)) + `]}`
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/VwbNEw": form, "GET /forms/plain": `{"name":"Plain"}`, "GET /forms/plain/submissions": two,
			"GET /forms/VwbNEw/submissions": submissions(false,
				submission("nameless", "2023-06-28T15:00:21.000Z", true, given("r", "1")),
				submission("undated", "", true, past)),
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, "2023-07-01T00:00:00Z", nil)
		var got []string
		for _, operation := range append(first.GetOperations(), read(t, executor, "2023-07-01T00:00:00Z", first.GetCheckpoint()).GetOperations()...) {
			got = append(got, operation.GetSkipped().GetExternalId()+" "+operation.GetSkipped().GetReason().String())
		}
		want := []string{
			"nameless SKIPPED_RECORD_REASON_INVALID", "undated SKIPPED_RECORD_REASON_INVALID", "two SKIPPED_RECORD_REASON_UNREPRESENTABLE",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("skipped = %v", got)
		}
	})
}

func TestARefusedImportSaysWhy(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		http.StatusUnauthorized:    v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		http.StatusForbidden:       v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		http.StatusNotFound:        v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		http.StatusTooManyRequests: v1.IssueKind_ISSUE_KIND_THROTTLED,
		http.StatusBadGateway:      v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		http.StatusFound:           v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *service {
			s := open(map[string]string{"GET /forms/VwbNEw": form})
			s.status["GET /forms/VwbNEw/submissions"] = status
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			page := read(t, executor, "", nil)
			if page.GetIssue().GetKind() != issue || len(page.GetCheckpoint()) != 0 || len(s.sent) != 2 {
				t.Fatalf("%d: page = %v after %v", status, page, s.sent)
			}
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(tally.New(&http.Client{Transport: open(map[string]string{"GET /users/me": user, "GET /forms": `{}`})})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, tally.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: tally.ID, SettingsVersion: version, Credentials: example.Account,
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
