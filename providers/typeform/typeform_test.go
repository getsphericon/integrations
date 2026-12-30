package typeform_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/typeform"
)

const (
	secret  = "a-long-random-secret"
	address = "https://app.example.com/hooks/example"
	token   = "a3a12ec67a1365927098a606107fac15"
)

var credentials = map[string]string{"accessToken": "tfp_example-token"}

// service answers "METHOD /path" and keeps the requests it was sent. A repeated key is answered in turn.
type service struct {
	host    string
	answers map[string]string
	status  map[string][]int
	mutex   sync.Mutex
	sent    []string
	bodies  map[string]string
	queries []string
	// paged answers GET /workspaces by the page asked for.
	paged map[string]string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != s.host || req.Header.Get("Authorization") != "Bearer tfp_example-token" {
		return nil, fmt.Errorf("unexpected host or token")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + req.URL.Path
	s.sent = append(s.sent, call)
	s.queries = append(s.queries, req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		if s.bodies == nil {
			s.bodies = map[string]string{}
		}
		s.bodies[call] = string(body)
	}
	status, answer := http.StatusNotFound, `{"code":"NOT_EXISTING_ID"}`
	if paged, ok := s.paged[req.URL.Query().Get("page")]; ok && call == "GET /workspaces" {
		status, answer = http.StatusOK, paged
	}
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := s.status[call]; len(set) != 0 {
		status, s.status[call] = set[0], set[1:]
		if status != http.StatusOK {
			answer = `{"code":"REFUSED","description":"private-value"}`
			if status == http.StatusForbidden {
				answer = `{"code":"FORBIDDEN"}`
			}
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func open(answers map[string]string) *service {
	return &service{host: "api.typeform.com", answers: answers, status: map[string][]int{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			if err := registry.Register(typeform.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor, given map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Access: integrations.ByCredentials(given)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

const workspaces = `{"total_items":2,"page_count":1,"items":[
	{"id":"w2","account_id":"01HZ000000000000000000000A","name":"Team","shared":true},
	{"id":"w1","account_id":"01HZ000000000000000000000A","name":"My workspace","shared":false}]}`

func TestAnOrganizationIsNamedWhenTheTokenSeesSeveral(t *testing.T) {
	// The second page holds the second organization.
	first := `{"page_count":2,"items":[{"account_id":"01HZ000000000000000000000B"}]}`
	second := `{"page_count":2,"items":[{"account_id":"01HZ000000000000000000000A"}]}`
	for _, tc := range []struct {
		named, account string
		issue          v1.IssueKind
	}{
		{"", "", v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{"01HZ000000000000000000000B", "01HZ000000000000000000000B", 0},
		{"01HZ000000000000000000000A", "01HZ000000000000000000000A", 0},
		{"01HZ000000000000000000000C", "", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		each(t, func() *service {
			s := open(map[string]string{"GET /forms": `{"total_items":0,"items":[]}`})
			s.paged = map[string]string{"1": first, "2": second}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, map[string]string{"accessToken": "tfp_example-token", "organizationId": tc.named})
			if report.GetAccountId() != tc.account || report.GetIssue().GetKind() != tc.issue {
				t.Fatalf("%q: report = %v", tc.named, report)
			}
		})
	}
}

func TestABoundConnectionStaysWithItsOrganization(t *testing.T) {
	two := `{"page_count":1,"items":[{"account_id":"01HZ000000000000000000000A"},{"account_id":"01HZ000000000000000000000B"}]}`
	for _, tc := range []struct {
		bound, named, account string
		issue                 v1.IssueKind
	}{
		{"01HZ000000000000000000000B", "", "01HZ000000000000000000000B", 0},
		{"01HZ000000000000000000000B", "01HZ000000000000000000000A", "01HZ000000000000000000000A", 0},
		{"01HZ000000000000000000000C", "", "", v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		each(t, func() *service {
			return open(map[string]string{"GET /workspaces": two, "GET /forms": `{"total_items":0,"items":[]}`})
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{
					ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: tc.bound,
					Access: integrations.ByCredentials(map[string]string{"accessToken": "tfp_example-token", "organizationId": tc.named}),
				},
			})
			if err != nil || report.GetAccountId() != tc.account || report.GetIssue().GetKind() != tc.issue {
				t.Fatalf("%q, %q: report = %v, %v", tc.bound, tc.named, report, err)
			}
		})
	}
}

func TestConnectionIsNamedByTheOrganization(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /workspaces": workspaces, "GET /forms": `{"total_items":0,"items":[]}`})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		report := check(t, executor, credentials)
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != "01HZ000000000000000000000A" ||
			report.GetSubscriptionTopics()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatalf("report = %v", report)
		}
	})
}

func TestEachDataCenterHasItsOwnHost(t *testing.T) {
	for center, host := range map[string]string{"eu": "api.eu.typeform.com", "typeform.eu": "api.typeform.eu"} {
		each(t, func() *service {
			s := open(map[string]string{"GET /workspaces": workspaces})
			s.host = host
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			report := check(t, executor, map[string]string{"accessToken": "tfp_example-token", "dataCenter": center})
			if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("report = %v", report)
			}
		})
	}
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	each(t, func() *service {
		s := open(nil)
		s.status["GET /workspaces"] = []int{http.StatusBadRequest}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, credentials)
		if report.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN ||
			report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || len(s.sent) != 1 {
			t.Fatalf("report = %v", report)
		}
	})
}

func TestAWrongTokenAnsweredWith403IsInvalid(t *testing.T) {
	registry := executor.NewRegistry()
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"code":"AUTHENTICATION_ERROR"}`)), Request: req}, nil
	})}
	if err := registry.Register(typeform.New(client)); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []integrations.Executor{registry, integrationstest.Remote(t, registry)} {
		if report := check(t, executor, credentials); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("report = %v", report)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// The definition and answers follow Typeform's example webhook payload.
func payload(fields, answers string) string {
	return `{"event_id":"LtWXD3crgy","event_type":"form_response","form_response":{"form_id":"lT4Z3j","token":"` + token + `",
	"submitted_at":"2018-01-18T18:17:02Z","landed_at":"2018-01-18T18:07:02Z","hidden":{"email":"hidden@example.com"},
	"definition":{"id":"lT4Z3j","title":"Webhooks example","fields":[` + fields + `]},"answers":[` + answers + `]}}`
}

const (
	emailField  = `{"id":"SMEUb7VJz92Q","title":"Your email address","type":"email","ref":"readable_ref_email"}`
	emailAnswer = `{"type":"email","email":"laura@example.com","field":{"id":"SMEUb7VJz92Q","type":"email"}}`

	plainFields = emailField + `,
		{"id":"DlXFaesGBpoF","title":"Tell us more","type":"long_text"},
		{"id":"PNe8ZKBK8C2Q","title":"Which pictures do you like?","type":"picture_choice"},
		{"id":"Q7M2XAwY04dW","title":"Rating","type":"number"},
		{"id":"k6TP9oLGgHjl","title":"Favorite city","type":"multiple_choice"},
		{"id":"Kkkk","title":"Rating","type":"rating"},
		{"id":"F9M3CArY00dS","title":"Your file","type":"file_upload"},
		{"id":"T6E2XAwU83AS","title":"Pay","type":"payment"},
		{"id":"PhoneField","title":"Phone","type":"phone_number"},
		{"id":"Contact","title":"About you","type":"contact_info","properties":{"fields":[
			{"id":"First","title":"First name","type":"short_text","subfield_key":"first_name"},
			{"id":"Last","title":"Last name","type":"short_text","subfield_key":"last_name"}]}}`
	plainAnswers = emailAnswer + `,
		{"type":"text","text":"private-value","field":{"id":"DlXFaesGBpoF","type":"long_text"}},
		{"type":"choices","choices":{"ids":["a","b"],"labels":["London","Sydney"],"other":"private-value"},"field":{"id":"PNe8ZKBK8C2Q","type":"picture_choice"}},
		{"type":"number","number":5,"field":{"id":"Q7M2XAwY04dW","type":"number"}},
		{"type":"choice","choice":{"label":"London"},"field":{"id":"k6TP9oLGgHjl","type":"multiple_choice"}},
		{"type":"number","number":3,"field":{"id":"Kkkk","type":"rating"}},
		{"type":"file_url","file_url":"https://example.com/private-value","field":{"id":"F9M3CArY00dS","type":"file_upload"}},
		{"type":"payment","payment":{"last4":"1234","name":"private-value"},"field":{"id":"T6E2XAwU83AS","type":"payment"}},
		{"type":"phone_number","phone_number":"+44 20 7946 0958","field":{"id":"PhoneField","type":"phone_number"}},
		{"type":"text","text":"Laura","field":{"id":"First","type":"short_text"}},
		{"type":"text","text":"Palmer","field":{"id":"Last","type":"short_text"}}`

	consentFields = emailField + `,
		{"id":"gFFf3xAkJKsr","title":"Send me the newsletter","type":"legal"},
		{"id":"RUqkXSeXBXSd","title":"May we call you?","type":"yes_no"},
		{"id":"OU3E4w2zbpno","title":"Marketing","type":"checkbox","choices":[{"label":"Email me offers"}]}`
	consentAnswers = emailAnswer + `,
		{"type":"boolean","boolean":true,"field":{"id":"gFFf3xAkJKsr","type":"legal"}},
		{"type":"boolean","boolean":false,"field":{"id":"RUqkXSeXBXSd","type":"yes_no"}},
		{"type":"choices","choices":[{"id":"m3hE6bENFNpI","label":"Email me offers"}],"field":{"id":"OU3E4w2zbpno","type":"checkbox"}}`
)

func signed(body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers: []*v1.CallbackHeader{{Name: "Typeform-Signature", Values: [][]byte{
			[]byte("sha256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))),
		}}},
	}
}

func callback(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), req)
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

func TestAResponseWithoutAConsentAnswerIsAnEventAtOnce(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		first := callback(t, executor, signed(payload(plainFields, plainAnswers)))
		events := first.GetBusinessEvents()
		if first.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(events.GetOperations()) != 2 || len(s.sent) != 0 {
			t.Fatalf("reply = %v", first)
		}
		id := "response:lT4Z3j:" + token
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		if events.GetDeliveryId() != id || identify.GetMessageId() != id || track.GetMessageId() != id || identify.GetUserId() != "" ||
			track.GetEmail() != "laura@example.com" || track.GetOccurredAt().GetSeconds() != 1516299422 ||
			track.GetTrack().GetAction() != "Form Submitted" || track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("events = %v", events)
		}
		if got, want := object(t, identify.GetIdentify().GetTraitsJson()),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+442079460958"}`; got != want {
			t.Errorf("traits = %s", got)
		}
		want := `{"answers":{"Favorite city":"London","Rating":5,"Rating (2)":3,"Which pictures do you like?":["London","Sydney"]},` +
			`"formId":"lT4Z3j","formTitle":"Webhooks example","responseId":"` + token + `"}`
		if got := object(t, track.GetTrack().GetPropertiesJson()); got != want {
			t.Errorf("properties = %s", got)
		}
		// Typeform signs no time: a repeated delivery is the same delivery.
		if again := callback(t, executor, signed(payload(plainFields, plainAnswers))); again.GetBusinessEvents().GetDeliveryId() != id {
			t.Fatalf("replay = %v", again)
		}
	})
}

func TestAResponseThatNamesNoOnePersonIsIgnored(t *testing.T) {
	const second = `,{"id":"Friend","title":"A friend's email","type":"email"}`
	friend := `{"type":"email","email":"friend@example.com","field":{"id":"Friend","type":"email"}}`
	for name, body := range map[string]string{
		"two email questions, one answered": payload(emailField+second, emailAnswer),
		"only the friend's is answered":     payload(emailField+second, friend),
		"a second one inside contact info":  payload(emailField+`,{"id":"C","type":"contact_info","properties":{"fields":[{"id":"Friend","type":"email"}]}}`, emailAnswer),
		"an email in a hidden field only":   payload(`{"id":"Kkkk","title":"Rating","type":"rating"}`, `{"type":"number","number":3,"field":{"id":"Kkkk","type":"rating"}}`),
		"no answer to the email question":   payload(emailField, ""),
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
	body := payload(plainFields, plainAnswers)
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
		"forged":       {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":     {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no secret":    {unconfigured, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":     {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no token":     {signed(`{"event_type":"form_response","form_response":{"form_id":"lT4Z3j"}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"partial form": {signed(`{"event_type":"form_response_partial"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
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

// The form as the Forms API gives it: the choices of a checkbox are among its properties.
const form = `{"id":"lT4Z3j","title":"Webhooks example","fields":[
	{"id":"SMEUb7VJz92Q","title":"Your email address","type":"email","validations":{"required":true}},
	{"id":"gFFf3xAkJKsr","title":"Send me the newsletter","type":"legal","validations":{"required":false}},
	{"id":"RUqkXSeXBXSd","title":"May we call you?","type":"yes_no"},
	{"id":"Group","title":"More","type":"group","properties":{"fields":[
		{"id":"OU3E4w2zbpno","title":"Marketing","type":"checkbox","properties":{"choices":[{"label":"Email me offers"}]},"validations":{"required":false}}]}},
	{"id":"Recall","title":"Do you agree, {{field:name}}?","type":"yes_no","validations":{"required":false}}]}`

func reference(t *testing.T, executor integrations.Executor, fields, answers string) *v1.NotificationReference {
	t.Helper()
	events := callback(t, executor, signed(payload(fields, answers))).GetBusinessEvents()
	if len(events.GetNotificationReferences()) != 1 {
		t.Fatalf("events = %v", events)
	}
	ref := events.GetNotificationReferences()[0]
	if !integrations.ValidNotificationReference(ref) || ref.GetDeliveryId() != "response:lT4Z3j:"+token {
		t.Fatalf("reference = %v", ref)
	}
	return ref
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)},
		Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func answered(submission *v1.ConsentSubmission) []string {
	var all []string
	for _, a := range submission.GetAnswers() {
		all = append(all, fmt.Sprintf("%s ticked=%t required=%t %q", a.GetQuestionId(), a.GetTicked(), a.GetRequired(), a.GetWording()))
	}
	return all
}

// updated is the list of forms with the form last updated at the given time.
func updated(at string) string {
	return `{"total_items":1,"page_count":1,"items":[{"id":"lT4Z3j","last_updated_at":"` + at + `"}]}`
}

// readable is an account whose form is as it was before the response landed.
func readable(form string) *service {
	return open(map[string]string{"GET /forms/lT4Z3j": form, "GET /forms": updated("2018-01-18T18:07:01+00:00")})
}

func TestAConsentAnswerIsReportedAsTheFormAsksIt(t *testing.T) {
	each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		items := resolve(t, executor, reference(t, executor, consentFields, consentAnswers)).GetOperations().GetItems()
		if len(items) != 2 || items[0].GetMessageId() != "response:lT4Z3j:"+token {
			t.Fatalf("items = %v", items)
		}
		submission := items[1].GetTrack().GetConsentSubmission()
		want := []string{
			`gFFf3xAkJKsr ticked=true required=false "Send me the newsletter"`,
			// A question the form does not say is optional is reported as required.
			`RUqkXSeXBXSd ticked=false required=true "May we call you?"`,
			`OU3E4w2zbpno ticked=true required=false "Marketing\nEmail me offers"`,
		}
		if submission.GetFormId() != "lT4Z3j" || submission.GetFormName() != "Webhooks example" || !slices.Equal(answered(submission), want) {
			t.Fatalf("submission = %v", answered(submission))
		}
		properties := object(t, items[1].GetTrack().GetPropertiesJson())
		if !strings.Contains(properties, `"Send me the newsletter":true`) || !strings.Contains(properties, `"Marketing":["Email me offers"]`) {
			t.Errorf("properties = %s", properties)
		}
	})
}

func TestARewordedQuestionIsNoEvidence(t *testing.T) {
	reworded := strings.Replace(form, "Send me the newsletter", "Send me everything", 1)
	each(t, func() *service { return readable(reworded) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		items := resolve(t, executor, reference(t, executor, consentFields, consentAnswers)).GetOperations().GetItems()
		for _, a := range items[1].GetTrack().GetConsentSubmission().GetAnswers() {
			if a.GetQuestionId() == "gFFf3xAkJKsr" {
				t.Fatalf("answer = %v", a)
			}
		}
	})
}

func TestTheDescriptionIsPartOfTheWording(t *testing.T) {
	described := strings.Replace(form, `"type":"legal",`, `"type":"legal","properties":{"description":"We share your data with partners."},`, 1)
	described = strings.Replace(described, `"properties":{"choices"`, `"properties":{"description":"Once a week.","choices"`, 1)
	want := []string{"Send me the newsletter\nWe share your data with partners.", "May we call you?", "Marketing\nOnce a week.\nEmail me offers"}
	each(t, func() *service { return readable(described) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		items := resolve(t, executor, reference(t, executor, consentFields, consentAnswers)).GetOperations().GetItems()
		var reported, listed []string
		for _, a := range items[1].GetTrack().GetConsentSubmission().GetAnswers() {
			reported = append(reported, a.GetWording())
		}
		reply, err := executor.ListConsentForms(t.Context(), &v1.ListConsentFormsRequest{
			Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range reply.GetForms()[0].GetQuestions() {
			listed = append(listed, q.GetWording())
		}
		if !slices.Equal(reported, want) || !slices.Equal(listed, want) {
			t.Fatalf("reported %q, listed %q", reported, listed)
		}
	})
}

func TestAFormUpdatedSinceTheResponseRecordsNoConsent(t *testing.T) {
	for name, list := range map[string]string{
		"updated since":        updated("2018-01-18T18:10:00+00:00"),
		"in the same second":   updated("2018-01-18T18:07:02+00:00"),
		"no time of an update": updated(""),
		"not listed":           `{"total_items":0,"page_count":1,"items":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /forms/lT4Z3j": form, "GET /forms": list})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				items := resolve(t, executor, reference(t, executor, consentFields, consentAnswers)).GetOperations().GetItems()
				if len(items) != 2 || items[1].GetTrack().GetConsentSubmission() != nil {
					t.Fatalf("items = %v", items)
				}
			})
		})
	}
	t.Run("no landing time", func(t *testing.T) {
		each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
			body := strings.Replace(payload(consentFields, consentAnswers), `"landed_at":"2018-01-18T18:07:02Z",`, "", 1)
			ref := callback(t, executor, signed(body)).GetBusinessEvents().GetNotificationReferences()[0]
			items := resolve(t, executor, ref).GetOperations().GetItems()
			if items[1].GetTrack().GetConsentSubmission() != nil {
				t.Fatalf("items = %v", items)
			}
		})
	})
	t.Run("throttled", func(t *testing.T) {
		each(t, func() *service {
			s := readable(form)
			s.status["GET /forms"] = []int{http.StatusTooManyRequests}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			reply := resolve(t, executor, reference(t, executor, consentFields, consentAnswers))
			if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || reply.GetOperations() != nil {
				t.Fatalf("reply = %v", reply)
			}
		})
	})
}

func TestATickedAnswerOutlastsTheRestInAReference(t *testing.T) {
	fields, answers, current := emailField, emailAnswer, `{"id":"lT4Z3j","fields":[`
	for i := range 20 {
		id := "Question" + strconv.Itoa(i)
		question := `{"id":"` + id + `","title":"Question ` + strconv.Itoa(i) + `","type":"yes_no"`
		fields += "," + question + `}`
		answers += `,{"type":"boolean","boolean":` + strconv.FormatBool(i == 19) + `,"field":{"id":"` + id + `","type":"yes_no"}}`
		current += question + `,"validations":{"required":false}},`
	}
	current = strings.TrimSuffix(current, ",") + `]}`
	each(t, func() *service { return readable(current) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		items := resolve(t, executor, reference(t, executor, fields, answers)).GetOperations().GetItems()
		got := answered(items[1].GetTrack().GetConsentSubmission())
		if !slices.Contains(got, `Question19 ticked=true required=false "Question 19"`) {
			t.Fatalf("answers = %v", got)
		}
	})
}

func TestAReferenceNamesTheResponseAndThePerson(t *testing.T) {
	fields := consentFields + `,{"id":"PhoneField","title":"Phone","type":"phone_number"}`
	answers := consentAnswers + `,{"type":"phone_number","phone_number":"+44 20 7946 0958","field":{"id":"PhoneField","type":"phone_number"}}`
	each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		ref := reference(t, executor, fields, answers)
		if ref.GetId() != token || ref.GetPerson().GetEmail() != "laura@example.com" || ref.GetPerson().GetPhone() != "+442079460958" {
			t.Fatalf("reference = %v", ref)
		}
	})
}

// labelled is the given number of picture choice questions, each answered with twenty long labels.
func labelled(questions int) (fields, answers string) {
	labels := strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("l", 200)+`",`, 20), ",")
	for i := range questions {
		id := "Picture" + strconv.Itoa(i)
		fields += `,{"id":"` + id + `","title":"Picture ` + strconv.Itoa(i) + `","type":"picture_choice"}`
		answers += `,{"type":"choices","choices":{"labels":[` + labels + `]},"field":{"id":"` + id + `","type":"picture_choice"}}`
	}
	return fields, answers
}

func TestAReferenceStaysWithinItsBound(t *testing.T) {
	for questions, omitted := range map[int]bool{2: false, 6: true} {
		fields, answers := labelled(questions)
		each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
			// The long answers come first, so that the consent answers are the ones given up if any are.
			ref := reference(t, executor, consentFields+fields, emailAnswer+answers+strings.TrimPrefix(consentAnswers, emailAnswer))
			items := resolve(t, executor, ref).GetOperations().GetItems()
			properties := object(t, items[1].GetTrack().GetPropertiesJson())
			if len(items[1].GetTrack().GetConsentSubmission().GetAnswers()) != 3 ||
				strings.Contains(properties, `"answersOmitted":true`) != omitted {
				t.Fatalf("%d: items = %v", questions, items)
			}
		})
	}
}

func TestAFormThatCannotBeReadSettlesOrWaits(t *testing.T) {
	for _, tc := range []struct {
		status int
		issue  v1.IssueKind
		reason v1.NotificationIgnoreReason
	}{
		{http.StatusNotFound, 0, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		{http.StatusForbidden, 0, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED},
		{http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		{http.StatusTooManyRequests, v1.IssueKind_ISSUE_KIND_THROTTLED, 0},
		{http.StatusInternalServerError, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status["GET /forms/lT4Z3j"] = []int{tc.status}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			reply := resolve(t, executor, reference(t, executor, consentFields, consentAnswers))
			if reply.GetIssue().GetKind() != tc.issue || reply.GetIgnored() != tc.reason || reply.GetOperations() != nil {
				t.Fatalf("%d: reply = %v", tc.status, reply)
			}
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
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)}, TopicId: "responses",
		Url: address, Active: active, Parameters: map[string]string{"formIds": forms},
		VerificationSettings: map[string]string{"webhookSecret": secret}, PreviousParameters: previous,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// tag names the webhook of address.
const tag = "sphericon-e30728dfaddd44de"

// hook is the path of the webhook of the address on a form.
const hook = "/webhooks/sphericon-"

func changes(s *service) []string {
	var all []string
	for _, call := range s.sent {
		if !strings.HasPrefix(call, "GET ") {
			method, rest, _ := strings.Cut(call, " /forms/")
			id, tag, _ := strings.Cut(rest, "/")
			if len("/"+tag) != len(hook)+16 || !strings.HasPrefix("/"+tag, hook) {
				return []string{"unexpected path " + call}
			}
			all = append(all, method+" "+id)
		}
	}
	slices.Sort(all)
	return all
}

const twoPages = `{"total_items":3,"page_count":1,"items":[
	{"id":"aaa","title":"A","_links":{"responses":"https://api.typeform.com/forms/aaa/responses"}},
	{"id":"bbb","title":"B"},{"id":"ccc","title":"C"}]}`

func TestTheNamedFormsHaveAWebhookAndThoseNoLongerNamedDoNot(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms": twoPages})
		s.answers["PUT /forms/aaa/webhooks/"+tag] = `{}`
		s.answers["DELETE /forms/bbb/webhooks/"+tag] = ``
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		if reply := subscribe(t, executor, true, "aaa"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		// Nothing was registered before, so no other form of the account is touched.
		if got := changes(s); !slices.Equal(got, []string{"PUT aaa"}) {
			t.Fatalf("changes = %v", got)
		}
		want := `{"enabled":true,"event_types":{"form_response":true},"secret":"` + secret + `","url":"` + address + `","verify_ssl":true}`
		if got := strings.TrimSpace(s.bodies["PUT /forms/aaa/webhooks/"+tag]); got != want {
			t.Errorf("body = %s", got)
		}
		s.sent = nil
		// The webhook of zzz is not there to remove, which is success.
		if reply := subscribe(t, executor, true, "aaa", "aaa,bbb", "bbb, zzz"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		if got := changes(s); !slices.Equal(got, []string{"DELETE bbb", "DELETE zzz", "PUT aaa"}) {
			t.Fatalf("changes = %v", got)
		}
		s.sent = nil
		if reply := subscribe(t, executor, false, "aaa", "aaa,bbb"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		// Removing reads nothing: the forms are known.
		if got := changes(s); len(s.sent) != 2 || !slices.Equal(got, []string{"DELETE aaa", "DELETE bbb"}) {
			t.Fatalf("sent = %v", s.sent)
		}
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	away := strings.Replace(twoPages, "api.typeform.com", "api.typeform.eu", 1)
	for name, tc := range map[string]struct {
		forms, list string
		status      int
		issue       v1.IssueKind
	}{
		"no forms named":      {"", twoPages, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a form that is gone": {"gone", twoPages, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"another data center": {"aaa", away, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"no write scope":      {"aaa", twoPages, http.StatusForbidden, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{"GET /forms": tc.list})
				if tc.status != 0 {
					s.status["PUT /forms/aaa/webhooks/"+tag] = []int{tc.status}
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

func TestAThrottledSubscriptionIsTriedAgain(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms": twoPages, "PUT /forms/aaa/webhooks/" + tag: `{}`})
		for _, call := range []string{"GET /forms", "PUT /forms/aaa/webhooks/" + tag, "DELETE /forms/bbb/webhooks/" + tag} {
			s.status[call] = []int{http.StatusTooManyRequests}
		}
		s.answers["DELETE /forms/bbb/webhooks/"+tag] = ``
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		if reply := subscribe(t, executor, true, "aaa", "bbb,ccc"); reply.GetIssue().GetKind() != 0 {
			t.Fatalf("reply = %v", reply)
		}
		if got := changes(s); !slices.Equal(got, []string{"DELETE bbb", "DELETE bbb", "DELETE ccc", "PUT aaa", "PUT aaa"}) {
			t.Fatalf("changes = %v", got)
		}
	})
}

func TestADroppedFormIsRemovedThoughANamedOneCannotBeRegistered(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms": twoPages})
		s.status["PUT /forms/aaa/webhooks/"+tag] = []int{http.StatusForbidden}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "aaa", "bbb")
		if got := changes(s); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || !slices.Equal(got, []string{"DELETE bbb", "PUT aaa"}) {
			t.Fatalf("reply = %v after %v", reply, got)
		}
	})
}

// The largest change the topic takes, every form replaced, fits in one call at Typeform's two
// requests a second. The clock is the test's own.
func TestTheLargestChangeFitsOneCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var named, dropped, listed []string
		s := open(map[string]string{})
		for i := range 10 {
			id := "new" + strconv.Itoa(i)
			named, dropped = append(named, id), append(dropped, "old"+strconv.Itoa(i))
			listed = append(listed, `{"id":"`+id+`"}`)
		}
		for _, id := range named {
			s.answers["PUT /forms/"+id+"/webhooks/"+tag] = `{}`
		}
		s.answers["GET /forms"] = `{"total_items":10,"page_count":1,"items":[` + strings.Join(listed, ",") + `]}`
		var last time.Time
		var mutex sync.Mutex
		taken := 0
		limited := roundTrip(func(req *http.Request) (*http.Response, error) {
			mutex.Lock()
			defer mutex.Unlock()
			if !last.IsZero() && time.Since(last) < 500*time.Millisecond {
				return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
			}
			last, taken = time.Now(), taken+1
			return s.RoundTrip(req)
		})
		registry := executor.NewRegistry()
		if err := registry.Register(typeform.New(&http.Client{Transport: limited})); err != nil {
			t.Fatal(err)
		}
		reply := subscribe(t, registry, true, strings.Join(named, ","), strings.Join(dropped, ","))
		if reply.GetIssue().GetKind() != 0 || taken != 21 {
			t.Fatalf("reply = %v after %d requests", reply, taken)
		}
	})
}

func TestEveryPageOfFormsIsRead(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /forms": `{"total_items":3,"page_count":3,"items":[{"id":"bbb"}]}`})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		subscribe(t, executor, true, "bbb")
		// The most recently updated come first, so that a form just edited is among those read in time.
		const order = "order_by=desc&page=%d&page_size=200&sort_by=last_updated_at"
		if want := []string{fmt.Sprintf(order, 1), fmt.Sprintf(order, 2), fmt.Sprintf(order, 3)}; !slices.Equal(s.queries[:3], want) {
			t.Fatalf("queries = %v", s.queries)
		}
	})
}

func TestFormsThatAskAYesOrANoAreListed(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{
			"GET /forms":        `{"total_items":3,"page_count":1,"items":[{"id":"lT4Z3j"},{"id":"plain"},{"id":"gone"}]}`,
			"GET /forms/lT4Z3j": form, "GET /forms/plain": `{"id":"plain","title":"Plain","fields":[{"id":"a","title":"Email","type":"email"}]}`,
		})
		s.status["GET /forms/lT4Z3j"] = []int{http.StatusTooManyRequests}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		reply, err := executor.ListConsentForms(t.Context(), &v1.ListConsentFormsRequest{
			Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(reply.GetForms()) != 1 || reply.GetForms()[0].GetId() != "lT4Z3j" || reply.GetIncomplete() || reply.GetIssue().GetKind() != 0 {
			t.Fatalf("forms = %v", reply)
		}
		var questions []string
		for _, q := range reply.GetForms()[0].GetQuestions() {
			questions = append(questions, fmt.Sprintf("%s %t", q.GetId(), q.GetRequired()))
		}
		if want := []string{"gFFf3xAkJKsr false", "RUqkXSeXBXSd true", "OU3E4w2zbpno false"}; !slices.Equal(questions, want) {
			t.Fatalf("questions = %v", questions)
		}
	})
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)}, StreamId: "responses",
		SyncMode: "backfill", Parameters: map[string]string{"formIds": "lT4Z3j,plain"}, Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: "2018-01-19T00:00:00Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// item is a response as the Responses API lists it.
func item(id, submitted string) string {
	return `{"token":"` + id + `","response_id":"` + id + `","submitted_at":"` + submitted + `","answers":[` + consentAnswers + `]}`
}

func TestPastResponsesAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	items := []string{item(token, "2018-01-18T18:17:02Z"), item("later", "2018-01-19T00:00:00Z")}
	for i := range 98 {
		items = append(items, item("older"+strconv.Itoa(i), "2017-09-14T22:38:22Z"))
	}
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/lT4Z3j": form, "GET /forms/lT4Z3j/responses": `{"total_items":1,"items":[` + strings.Join(items, ",") + `]}`,
			"GET /forms/plain": `{"id":"plain","title":"Plain","fields":[` + emailField + `]}`, "GET /forms/plain/responses": `{"total_items":1,"items":[]}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		if len(first.GetOperations()) != 99 || first.GetComplete() {
			t.Fatalf("page has %d operations, complete %t", len(first.GetOperations()), first.GetComplete())
		}
		event := first.GetOperations()[0].GetEvent()
		if event.GetMessageId() != "response:lT4Z3j:"+token || event.GetEmail() != "laura@example.com" ||
			event.GetTrack().GetAction() != "Form Submitted" || event.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("event = %v", event)
		}
		second := read(t, executor, first.GetCheckpoint())
		if s.queries[len(s.queries)-1] != "before=older97&page_size=100" {
			t.Fatalf("query = %v", s.queries)
		}
		// The fixture repeats its page, so the cursor stands. The next form follows the last page.
		s.answers["GET /forms/lT4Z3j/responses"] = `{"total_items":0,"items":[]}`
		third := read(t, executor, second.GetCheckpoint())
		last := read(t, executor, third.GetCheckpoint())
		if third.GetComplete() || !last.GetComplete() || len(last.GetOperations()) != 0 {
			t.Fatalf("third = %v, last = %v", third, last)
		}
	})
}

func TestAResponseNoEventCanBeMadeOfIsNamedAsSkipped(t *testing.T) {
	const friendly = `{"id":"plain","title":"Plain","fields":[` + emailField + `,{"id":"Friend","type":"email"}]}`
	lone := func(id, submitted, answers string) string {
		return `{"token":"` + id + `","submitted_at":"` + submitted + `","answers":[` + answers + `]}`
	}
	items := []string{
		lone("nameless", "2018-01-18T18:17:02Z", ""),
		lone("undated", "", emailAnswer),
		// Past the window, so the read is not about it.
		lone("later", "2018-01-19T00:00:00Z", ""),
	}
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/lT4Z3j": form, "GET /forms/lT4Z3j/responses": `{"total_items":1,"items":[` + strings.Join(items, ",") + `]}`,
			"GET /forms/plain": friendly, "GET /forms/plain/responses": `{"total_items":1,"items":[` + lone("two", "2018-01-18T18:17:02Z", emailAnswer) + `]}`,
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, nil)
		var got []string
		for _, operation := range append(first.GetOperations(), read(t, executor, first.GetCheckpoint()).GetOperations()...) {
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

func TestAThrottledImportIsReadAgain(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms/lT4Z3j": form})
		s.status["GET /forms/lT4Z3j/responses"] = []int{http.StatusTooManyRequests}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || len(page.GetCheckpoint()) != 0 {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestAnImportOfAFormThatIsGoneAsksForTheForms(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(typeform.New(&http.Client{Transport: open(map[string]string{"GET /workspaces": workspaces})})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, typeform.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

// The list may be left out when it is empty, so the total tells a page from another answer.
func TestAPageWithoutItsTotalIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"total_items":0,"page_count":0,"items":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /forms/lT4Z3j": form, "GET /forms/lT4Z3j/responses": test.body})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				page := read(t, executor, nil)
				// Another form of the import follows an empty one.
				if page.GetIssue().GetKind() != test.want || page.GetComplete() || (len(page.GetCheckpoint()) != 0) != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}
