package typeform_test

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
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/typeform"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secret  = "a-long-random-secret"
	address = "https://app.example.com/hooks/example"
	token   = "a3a12ec67a1365927098a606107fac15"
	// messageID is the id of the events of the response with the token.
	messageID = "response:lT4Z3j:" + token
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
	queries []url.Values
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
	s.queries = append(s.queries, req.URL.Query())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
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
	return &service{host: "api.typeform.com", answers: answers, status: map[string][]int{}, bodies: map[string]string{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(typeform.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
	return report
}

const workspaces = `{"total_items":2,"page_count":1,"items":[
	{"id":"w2","account_id":"01HZ000000000000000000000A","name":"Team","shared":true},
	{"id":"w1","account_id":"01HZ000000000000000000000A","name":"My workspace","shared":false}]}`

func TestAnOrganizationIsNamedWhenTheTokenSeesSeveral(t *testing.T) {
	// The second page holds the second organization.
	first := `{"page_count":2,"items":[{"account_id":"01HZ000000000000000000000B"}]}`
	second := `{"page_count":2,"items":[{"account_id":"01HZ000000000000000000000A"}]}`
	for name, tc := range map[string]struct {
		named, account string
		issue          v1.IssueKind
	}{
		"none named":             {"", "", v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"one of the first page":  {"01HZ000000000000000000000B", "01HZ000000000000000000000B", 0},
		"one of the second page": {"01HZ000000000000000000000A", "01HZ000000000000000000000A", 0},
		"one it does not see":    {"01HZ000000000000000000000C", "", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{"GET /forms": `{"total_items":0,"items":[]}`})
				s.paged = map[string]string{"1": first, "2": second}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				report := check(t, executor, map[string]string{"accessToken": "tfp_example-token", "organizationId": tc.named})
				assert.Equal(t, tc.account, report.GetAccountId())
				assert.Equal(t, tc.issue, report.GetIssue().GetKind())
			})
		})
	}
}

func TestABoundConnectionStaysWithItsOrganization(t *testing.T) {
	two := `{"page_count":1,"items":[{"account_id":"01HZ000000000000000000000A"},{"account_id":"01HZ000000000000000000000B"}]}`
	for name, tc := range map[string]struct {
		bound, named, account string
		issue                 v1.IssueKind
	}{
		"none named":          {"01HZ000000000000000000000B", "", "01HZ000000000000000000000B", 0},
		"another named":       {"01HZ000000000000000000000B", "01HZ000000000000000000000A", "01HZ000000000000000000000A", 0},
		"bound to one unseen": {"01HZ000000000000000000000C", "", "", v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /workspaces": two, "GET /forms": `{"total_items":0,"items":[]}`})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{
						ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: tc.bound,
						Access: integrations.ByCredentials(map[string]string{"accessToken": "tfp_example-token", "organizationId": tc.named}),
					},
				})
				require.NoError(t, err)
				assert.Equal(t, tc.account, report.GetAccountId())
				assert.Equal(t, tc.issue, report.GetIssue().GetKind())
			})
		})
	}
}

func TestConnectionIsNamedByTheOrganization(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{"GET /workspaces": workspaces, "GET /forms": `{"total_items":0,"items":[]}`})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		report := check(t, executor, credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		assert.Equal(t, "01HZ000000000000000000000A", report.GetAccountId())
		require.NotEmpty(t, report.GetSubscriptionTopics())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetSubscriptionTopics()[0].GetAvailability())
	})
}

func TestEachDataCenterHasItsOwnHost(t *testing.T) {
	for center, host := range map[string]string{"eu": "api.eu.typeform.com", "typeform.eu": "api.typeform.eu"} {
		t.Run(center, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{"GET /workspaces": workspaces})
				s.host = host
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				report := check(t, executor, map[string]string{"accessToken": "tfp_example-token", "dataCenter": center})
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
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
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, report.GetAccess())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, report.GetIssue().GetKind())
		assert.Equal(t, []string{"GET /workspaces"}, s.sent)
	})
}

func TestAWrongTokenAnsweredWith403IsInvalid(t *testing.T) {
	registry := executor.NewRegistry()
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"code":"AUTHENTICATION_ERROR"}`)), Request: req}, nil
	})}
	require.NoError(t, registry.Register(typeform.New(client)))
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			report := check(t, executor, credentials)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func question(id, title, kind string) object {
	return object{"id": id, "title": title, "type": kind}
}

// answer is the answer to a question of the given type. Its value is in a field named after its own type.
func answer(kind string, value any, id, question string) object {
	return object{"type": kind, kind: value, "field": object{"id": id, "type": question}}
}

// The definition and answers follow Typeform's example webhook payload.
var (
	emailField  = object{"id": "SMEUb7VJz92Q", "title": "Your email address", "type": "email", "ref": "readable_ref_email"}
	emailAnswer = answer("email", "laura@example.com", "SMEUb7VJz92Q", "email")

	plainFields = []object{
		emailField,
		question("DlXFaesGBpoF", "Tell us more", "long_text"),
		question("PNe8ZKBK8C2Q", "Which pictures do you like?", "picture_choice"),
		question("Q7M2XAwY04dW", "Rating", "number"),
		question("k6TP9oLGgHjl", "Favorite city", "multiple_choice"),
		question("Kkkk", "Rating", "rating"),
		question("F9M3CArY00dS", "Your file", "file_upload"),
		question("T6E2XAwU83AS", "Pay", "payment"),
		question("PhoneField", "Phone", "phone_number"),
		{"id": "Contact", "title": "About you", "type": "contact_info", "properties": object{"fields": list{
			object{"id": "First", "title": "First name", "type": "short_text", "subfield_key": "first_name"},
			object{"id": "Last", "title": "Last name", "type": "short_text", "subfield_key": "last_name"},
		}}},
	}
	plainAnswers = []object{
		emailAnswer,
		answer("text", "private-value", "DlXFaesGBpoF", "long_text"),
		answer("choices", object{"ids": list{"a", "b"}, "labels": list{"London", "Sydney"}, "other": "private-value"}, "PNe8ZKBK8C2Q", "picture_choice"),
		answer("number", 5, "Q7M2XAwY04dW", "number"),
		answer("choice", object{"label": "London"}, "k6TP9oLGgHjl", "multiple_choice"),
		answer("number", 3, "Kkkk", "rating"),
		answer("file_url", "https://example.com/private-value", "F9M3CArY00dS", "file_upload"),
		answer("payment", object{"last4": "1234", "name": "private-value"}, "T6E2XAwU83AS", "payment"),
		answer("phone_number", "+44 20 7946 0958", "PhoneField", "phone_number"),
		answer("text", "Laura", "First", "short_text"),
		answer("text", "Palmer", "Last", "short_text"),
	}

	consentFields = []object{
		emailField,
		question("gFFf3xAkJKsr", "Send me the newsletter", "legal"),
		question("RUqkXSeXBXSd", "May we call you?", "yes_no"),
		{"id": "OU3E4w2zbpno", "title": "Marketing", "type": "checkbox", "choices": list{object{"label": "Email me offers"}}},
	}
	consentAnswers = []object{
		emailAnswer,
		answer("boolean", true, "gFFf3xAkJKsr", "legal"),
		answer("boolean", false, "RUqkXSeXBXSd", "yes_no"),
		answer("choices", list{object{"id": "m3hE6bENFNpI", "label": "Email me offers"}}, "OU3E4w2zbpno", "checkbox"),
	}
)

func payload(fields, answers []object) string {
	return jsontest.Of(object{
		"event_id": "LtWXD3crgy", "event_type": "form_response",
		"form_response": object{
			"form_id": "lT4Z3j", "token": token, "submitted_at": "2018-01-18T18:17:02Z", "landed_at": "2018-01-18T18:07:02Z",
			"hidden":     object{"email": "hidden@example.com"},
			"definition": object{"id": "lT4Z3j", "title": "Webhooks example", "fields": fields},
			"answers":    answers,
		},
	})
}

func signed(body string) *v1.VerifyCallbackRequest { return signedWith(body, secret) }

func signedWith(body, with string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(with))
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
	require.NoError(t, err)
	return reply
}

func TestAResponseWithoutAConsentAnswerIsAnEventAtOnce(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, s *service) {
		first := callback(t, executor, signed(payload(plainFields, plainAnswers)))
		events := first.GetBusinessEvents()
		require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, first.GetOutcome())
		require.Len(t, events.GetOperations(), 2)
		assert.Empty(t, s.sent)
		identify, track := events.GetOperations()[0], events.GetOperations()[1]
		assert.Equal(t, messageID, events.GetDeliveryId())
		for _, operation := range events.GetOperations() {
			assert.Equal(t, messageID, operation.GetMessageId())
			assert.Empty(t, operation.GetUserId())
		}
		assert.Equal(t, "laura@example.com", track.GetEmail())
		assert.Equal(t, int64(1516299422), track.GetOccurredAt().GetSeconds())
		assert.Equal(t, "Form Submitted", track.GetTrack().GetAction())
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(),
			`{"email":"laura@example.com","firstName":"Laura","lastName":"Palmer","phone":"+442079460958"}`)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(object{
			"answers": object{
				"Favorite city": "London", "Rating": 5, "Rating (2)": 3, "Which pictures do you like?": list{"London", "Sydney"},
			},
			"formId": "lT4Z3j", "formTitle": "Webhooks example", "responseId": token,
		}))
		// Typeform signs no time: a repeated delivery is the same delivery.
		again := callback(t, executor, signed(payload(plainFields, plainAnswers)))
		assert.Equal(t, messageID, again.GetBusinessEvents().GetDeliveryId())
	})
}

func TestAResponseThatNamesNoOnePersonIsIgnored(t *testing.T) {
	second := question("Friend", "A friend's email", "email")
	friend := answer("email", "friend@example.com", "Friend", "email")
	contact := object{"id": "C", "type": "contact_info", "properties": object{"fields": list{object{"id": "Friend", "type": "email"}}}}
	for name, body := range map[string]string{
		"two email questions, one answered": payload([]object{emailField, second}, []object{emailAnswer}),
		"only the friend's is answered":     payload([]object{emailField, second}, []object{friend}),
		"a second one inside contact info":  payload([]object{emailField, contact}, []object{emailAnswer}),
		"an email in a hidden field only":   payload([]object{question("Kkkk", "Rating", "rating")}, []object{answer("number", 3, "Kkkk", "rating")}),
		"no answer to the email question":   payload([]object{emailField}, []object{}),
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
	body := payload(plainFields, plainAnswers)
	forged := signed(body)
	forged.Body = []byte(strings.Replace(body, "laura@", "other@", 1))
	unsigned := signed(body)
	unsigned.Headers = nil
	for name, tc := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"forged":       {forged, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":     {unsigned, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":     {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no token":     {signed(`{"event_type":"form_response","form_response":{"form_id":"lT4Z3j"}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"partial form": {signed(`{"event_type":"form_response_partial"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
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

// The form as the Forms API gives it: the choices of a checkbox are among its properties.
const form = `{"id":"lT4Z3j","title":"Webhooks example","fields":[
	{"id":"SMEUb7VJz92Q","title":"Your email address","type":"email","validations":{"required":true}},
	{"id":"gFFf3xAkJKsr","title":"Send me the newsletter","type":"legal","validations":{"required":false}},
	{"id":"RUqkXSeXBXSd","title":"May we call you?","type":"yes_no"},
	{"id":"Group","title":"More","type":"group","properties":{"fields":[
		{"id":"OU3E4w2zbpno","title":"Marketing","type":"checkbox","properties":{"choices":[{"label":"Email me offers"}]},"validations":{"required":false}}]}},
	{"id":"Recall","title":"Do you agree, {{field:name}}?","type":"yes_no","validations":{"required":false}}]}`

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				// Anyone can sign with an empty key.
				req := signedWith(payload(plainFields, plainAnswers), "")
				req.Settings = settings
				reply := callback(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

// reference is the one a response with the body is kept as.
func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	references := callback(t, executor, signed(body)).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	require.True(t, integrations.ValidNotificationReference(references[0]))
	assert.Equal(t, messageID, references[0].GetDeliveryId())
	return references[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)},
		Reference: ref,
	})
	require.NoError(t, err)
	return reply
}

// resolved is what the person did, by the events that a response with the body becomes once its form is read.
func resolved(t *testing.T, executor integrations.Executor, body string) *v1.EventSourceTrack {
	t.Helper()
	items := resolve(t, executor, reference(t, executor, body)).GetOperations().GetItems()
	require.Len(t, items, 2)
	for _, item := range items {
		assert.Equal(t, messageID, item.GetMessageId())
	}
	require.NotNil(t, items[1].GetTrack())
	return items[1].GetTrack()
}

func answered(submission *v1.ConsentSubmission) []string {
	return lo.Map(submission.GetAnswers(), func(a *v1.ConsentAnswer, _ int) string {
		return fmt.Sprintf("%s ticked=%t required=%t %q", a.GetQuestionId(), a.GetTicked(), a.GetRequired(), a.GetWording())
	})
}

// updated is the list of forms with the form last updated at the given time.
func updated(at string) string {
	return jsontest.Of(object{"total_items": 1, "page_count": 1, "items": list{object{"id": "lT4Z3j", "last_updated_at": at}}})
}

// readable is an account whose form is as it was before the response landed.
func readable(form string) *service {
	return open(map[string]string{"GET /forms/lT4Z3j": form, "GET /forms": updated("2018-01-18T18:07:01+00:00")})
}

func TestAConsentAnswerIsReportedAsTheFormAsksIt(t *testing.T) {
	each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		track := resolved(t, executor, payload(consentFields, consentAnswers))
		submission := track.GetConsentSubmission()
		assert.Equal(t, "lT4Z3j", submission.GetFormId())
		assert.Equal(t, "Webhooks example", submission.GetFormName())
		assert.Equal(t, []string{
			`gFFf3xAkJKsr ticked=true required=false "Send me the newsletter"`,
			// A question the form does not say is optional is reported as required.
			`RUqkXSeXBXSd ticked=false required=true "May we call you?"`,
			`OU3E4w2zbpno ticked=true required=false "Marketing\nEmail me offers"`,
		}, answered(submission))
		jsontest.Same(t, track.GetPropertiesJson(), jsontest.Of(object{
			"answers": object{"Send me the newsletter": true, "May we call you?": false, "Marketing": list{"Email me offers"}},
			"formId":  "lT4Z3j", "formTitle": "Webhooks example", "responseId": token,
		}))
	})
}

func TestARewordedQuestionIsNoEvidence(t *testing.T) {
	reworded := jsontest.Edit(t, form, jsontest.Replace("/fields/1/title", "Send me everything"))
	each(t, func() *service { return readable(reworded) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		track := resolved(t, executor, payload(consentFields, consentAnswers))
		reported := lo.Map(track.GetConsentSubmission().GetAnswers(), func(a *v1.ConsentAnswer, _ int) string { return a.GetQuestionId() })
		assert.Equal(t, []string{"RUqkXSeXBXSd", "OU3E4w2zbpno"}, reported)
	})
}

func consentForms(t *testing.T, executor integrations.Executor) *v1.ListConsentFormsResponse {
	t.Helper()
	reply, err := executor.ListConsentForms(t.Context(), &v1.ListConsentFormsRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return reply
}

func TestTheDescriptionIsPartOfTheWording(t *testing.T) {
	described := jsontest.Edit(t, form,
		jsontest.Add("/fields/1/properties", object{"description": "We share your data with partners."}),
		jsontest.Add("/fields/3/properties/fields/0/properties/description", "Once a week."))
	want := []string{"Send me the newsletter\nWe share your data with partners.", "May we call you?", "Marketing\nOnce a week.\nEmail me offers"}
	each(t, func() *service { return readable(described) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		answers := resolved(t, executor, payload(consentFields, consentAnswers)).GetConsentSubmission().GetAnswers()
		reported := lo.Map(answers, func(a *v1.ConsentAnswer, _ int) string { return a.GetWording() })
		assert.Equal(t, want, reported)
		forms := consentForms(t, executor).GetForms()
		require.Len(t, forms, 1)
		listed := lo.Map(forms[0].GetQuestions(), func(q *v1.ConsentQuestion, _ int) string { return q.GetWording() })
		assert.Equal(t, want, listed)
	})
}

func TestAFormUpdatedSinceTheResponseRecordsNoConsent(t *testing.T) {
	for name, forms := range map[string]string{
		"updated since":        updated("2018-01-18T18:10:00+00:00"),
		"in the same second":   updated("2018-01-18T18:07:02+00:00"),
		"no time of an update": updated(""),
		"not listed":           `{"total_items":0,"page_count":1,"items":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return open(map[string]string{"GET /forms/lT4Z3j": form, "GET /forms": forms})
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				track := resolved(t, executor, payload(consentFields, consentAnswers))
				assert.Nil(t, track.GetConsentSubmission())
			})
		})
	}
	t.Run("no landing time", func(t *testing.T) {
		body := jsontest.Edit(t, payload(consentFields, consentAnswers), jsontest.Remove("/form_response/landed_at"))
		each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
			assert.Nil(t, resolved(t, executor, body).GetConsentSubmission())
		})
	})
	t.Run("throttled", func(t *testing.T) {
		each(t, func() *service {
			s := readable(form)
			s.status["GET /forms"] = []int{http.StatusTooManyRequests}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *service) {
			reply := resolve(t, executor, reference(t, executor, payload(consentFields, consentAnswers)))
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, reply.GetIssue().GetKind())
			assert.Nil(t, reply.GetOperations())
		})
	})
}

func TestATickedAnswerOutlastsTheRestInAReference(t *testing.T) {
	// The ids are long, so that the consent answers alone are past the bound of a reference.
	const questions = 100
	id := func(i int) string { return strings.Repeat("q", 200) + strconv.Itoa(i) }
	fields, answers, asked := []object{emailField}, []object{emailAnswer}, []object{}
	for i := range questions {
		title := "Question " + strconv.Itoa(i)
		fields = append(fields, question(id(i), title, "yes_no"))
		// Ticked at both ends, so that neither is kept for its place.
		answers = append(answers, answer("boolean", i == 0 || i == questions-1, id(i), "yes_no"))
		asked = append(asked, object{"id": id(i), "title": title, "type": "yes_no", "validations": object{"required": false}})
	}
	current := jsontest.Of(object{"id": "lT4Z3j", "fields": asked})
	each(t, func() *service { return readable(current) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		got := answered(resolved(t, executor, payload(fields, answers)).GetConsentSubmission())
		assert.Less(t, len(got), questions)
		assert.Contains(t, got, id(0)+` ticked=true required=false "Question 0"`)
		assert.Contains(t, got, id(questions-1)+` ticked=true required=false "Question 99"`)
	})
}

func TestAReferenceNamesTheResponseAndThePerson(t *testing.T) {
	fields := slices.Concat(consentFields, []object{question("PhoneField", "Phone", "phone_number")})
	answers := slices.Concat(consentAnswers, []object{answer("phone_number", "+44 20 7946 0958", "PhoneField", "phone_number")})
	each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		ref := reference(t, executor, payload(fields, answers))
		assert.Equal(t, token, ref.GetId())
		assert.Equal(t, "laura@example.com", ref.GetPerson().GetEmail())
		assert.Equal(t, "+442079460958", ref.GetPerson().GetPhone())
	})
}

// labelled is the given number of picture choice questions, each answered with twenty long labels.
func labelled(questions int) (fields, answers []object) {
	labels := slices.Repeat(list{strings.Repeat("l", 200)}, 20)
	for i := range questions {
		id := "Picture" + strconv.Itoa(i)
		fields = append(fields, question(id, "Picture "+strconv.Itoa(i), "picture_choice"))
		answers = append(answers, answer("choices", object{"labels": labels}, id, "picture_choice"))
	}
	return fields, answers
}

func TestAReferenceStaysWithinItsBound(t *testing.T) {
	for questions, omitted := range map[int]bool{2: false, 6: true} {
		t.Run(strconv.Itoa(questions)+" long answers", func(t *testing.T) {
			fields, answers := labelled(questions)
			// The long answers come first, so that the consent answers are the ones given up if any are.
			body := payload(slices.Concat(consentFields, fields), slices.Concat([]object{emailAnswer}, answers, consentAnswers[1:]))
			each(t, func() *service { return readable(form) }, func(t *testing.T, executor integrations.Executor, _ *service) {
				track := resolved(t, executor, body)
				assert.Len(t, track.GetConsentSubmission().GetAnswers(), 3)
				var properties struct{ AnswersOmitted bool }
				require.NoError(t, json.Unmarshal(track.GetPropertiesJson(), &properties))
				assert.Equal(t, omitted, properties.AnswersOmitted)
			})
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
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			each(t, func() *service {
				s := open(nil)
				s.status["GET /forms/lT4Z3j"] = []int{tc.status}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := resolve(t, executor, reference(t, executor, payload(consentFields, consentAnswers)))
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
				assert.Equal(t, tc.reason, reply.GetIgnored())
				assert.Nil(t, reply.GetOperations())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, forms string, earlier ...string) *v1.TopicSubscriptionResponse {
	t.Helper()
	previous := lo.Map(earlier, func(ids string, _ int) *v1.TopicParameters {
		return &v1.TopicParameters{Values: map[string]string{"formIds": ids}}
	})
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)}, TopicId: "responses",
		Url: address, Active: active, Parameters: map[string]string{"formIds": forms},
		VerificationSettings: map[string]string{"webhookSecret": secret}, PreviousParameters: previous,
	})
	require.NoError(t, err)
	return reply
}

// tag names the webhook of address.
const tag = "sphericon-e30728dfaddd44de"

// changes are the webhooks put and deleted, each by its form. A call to another path is named whole.
func changes(s *service) []string {
	var all []string
	for _, call := range s.sent {
		if strings.HasPrefix(call, "GET ") {
			continue
		}
		method, path, _ := strings.Cut(call, " ")
		if id, ok := strings.CutSuffix(path, "/webhooks/"+tag); ok {
			call = method + " " + strings.TrimPrefix(id, "/forms/")
		}
		all = append(all, call)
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
		require.Nil(t, subscribe(t, executor, true, "aaa").GetIssue())
		// Nothing was registered before, so no other form of the account is touched.
		require.Equal(t, []string{"PUT aaa"}, changes(s))
		jsontest.Same(t, []byte(s.bodies["PUT /forms/aaa/webhooks/"+tag]), jsontest.Of(object{
			"enabled": true, "event_types": object{"form_response": true}, "secret": secret, "url": address, "verify_ssl": true,
		}))
		s.sent = nil
		// The webhook of zzz is not there to remove, which is success.
		require.Nil(t, subscribe(t, executor, true, "aaa", "aaa,bbb", "bbb, zzz").GetIssue())
		assert.Equal(t, []string{"DELETE bbb", "DELETE zzz", "PUT aaa"}, changes(s))
		s.sent = nil
		require.Nil(t, subscribe(t, executor, false, "aaa", "aaa,bbb").GetIssue())
		// Removing reads nothing: the forms are known.
		assert.Len(t, s.sent, 2)
		assert.Equal(t, []string{"DELETE aaa", "DELETE bbb"}, changes(s))
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	away := jsontest.Edit(t, twoPages, jsontest.Replace("/items/0/_links/responses", "https://api.typeform.eu/forms/aaa/responses"))
	for name, tc := range map[string]struct {
		forms, list string
		status      int
		issue       v1.IssueKind
		changes     []string
	}{
		"no forms named":      {"", twoPages, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, nil},
		"a form that is gone": {"gone", twoPages, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, []string{"PUT gone"}},
		// Typeform would take the webhook and never call it.
		"another data center": {"aaa", away, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, nil},
		"no write scope":      {"aaa", twoPages, http.StatusForbidden, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{"PUT aaa"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{"GET /forms": tc.list, "PUT /forms/aaa/webhooks/" + tag: `{}`})
				if tc.status != 0 {
					s.status["PUT /forms/aaa/webhooks/"+tag] = []int{tc.status}
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := subscribe(t, executor, true, tc.forms)
				assert.Equal(t, tc.issue, reply.GetIssue().GetKind())
				assert.Equal(t, tc.changes, changes(s))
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
		require.Nil(t, subscribe(t, executor, true, "aaa", "bbb,ccc").GetIssue())
		assert.Equal(t, []string{"DELETE bbb", "DELETE bbb", "DELETE ccc", "PUT aaa", "PUT aaa"}, changes(s))
	})
}

func TestADroppedFormIsRemovedThoughANamedOneCannotBeRegistered(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms": twoPages})
		s.status["PUT /forms/aaa/webhooks/"+tag] = []int{http.StatusForbidden}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, "aaa", "bbb")
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, reply.GetIssue().GetKind())
		assert.Equal(t, []string{"DELETE bbb", "PUT aaa"}, changes(s))
	})
}

// The largest change the topic takes, every form replaced, fits in one call at Typeform's two
// requests a second. The clock is the test's own.
func TestTheLargestChangeFitsOneCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var named, dropped []string
		var listed []object
		s := open(map[string]string{})
		for i := range 10 {
			id := "new" + strconv.Itoa(i)
			named, dropped = append(named, id), append(dropped, "old"+strconv.Itoa(i))
			listed = append(listed, object{"id": id})
		}
		for _, id := range named {
			s.answers["PUT /forms/"+id+"/webhooks/"+tag] = `{}`
		}
		s.answers["GET /forms"] = jsontest.Of(object{"total_items": 10, "page_count": 1, "items": listed})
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
		require.NoError(t, registry.Register(typeform.New(&http.Client{Transport: limited})))
		reply := subscribe(t, registry, true, strings.Join(named, ","), strings.Join(dropped, ","))
		assert.Nil(t, reply.GetIssue())
		assert.Equal(t, 21, taken)
	})
}

func TestEveryPageOfFormsIsRead(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms":                     `{"total_items":3,"page_count":3,"items":[{"id":"bbb"}]}`,
			"PUT /forms/bbb/webhooks/" + tag: `{}`,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		require.Nil(t, subscribe(t, executor, true, "bbb").GetIssue())
		require.Equal(t, []string{"GET /forms", "GET /forms", "GET /forms", "PUT /forms/bbb/webhooks/" + tag}, s.sent)
		for i, query := range s.queries[:3] {
			// The most recently updated come first, so that a form just edited is among those read in time.
			assert.Equal(t, url.Values{
				"order_by": {"desc"}, "page": {strconv.Itoa(i + 1)}, "page_size": {"200"}, "sort_by": {"last_updated_at"},
			}, query)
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
		reply := consentForms(t, executor)
		assert.Nil(t, reply.GetIssue())
		assert.False(t, reply.GetIncomplete())
		require.Len(t, reply.GetForms(), 1)
		assert.Equal(t, "lT4Z3j", reply.GetForms()[0].GetId())
		questions := lo.Map(reply.GetForms()[0].GetQuestions(), func(q *v1.ConsentQuestion, _ int) string {
			return fmt.Sprintf("%s %t", q.GetId(), q.GetRequired())
		})
		assert.Equal(t, []string{"gFFf3xAkJKsr false", "RUqkXSeXBXSd true", "OU3E4w2zbpno false"}, questions)
	})
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: typeform.SettingsVersion, Id: "01HZ000000000000000000000A", Access: integrations.ByCredentials(credentials)}, StreamId: "responses",
		SyncMode: "backfill", Parameters: map[string]string{"formIds": "lT4Z3j,plain"}, Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: "2018-01-19T00:00:00Z"},
	})
	require.NoError(t, err)
	return page
}

// item is a response as the Responses API lists it.
func item(id, submitted string, answers ...object) object {
	return object{"token": id, "response_id": id, "submitted_at": submitted, "answers": append([]object{}, answers...)}
}

func responses(items ...object) string {
	return jsontest.Of(object{"total_items": len(items), "items": append([]object{}, items...)})
}

func plain(fields ...object) string {
	return jsontest.Of(object{"id": "plain", "title": "Plain", "fields": fields})
}

func TestPastResponsesAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	items := []object{item(token, "2018-01-18T18:17:02Z", consentAnswers...), item("later", "2018-01-19T00:00:00Z", consentAnswers...)}
	items = append(items, lo.Times(98, func(i int) object {
		return item("older"+strconv.Itoa(i), "2017-09-14T22:38:22Z", consentAnswers...)
	})...)
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/lT4Z3j": form, "GET /forms/lT4Z3j/responses": responses(items...),
			"GET /forms/plain": plain(emailField), "GET /forms/plain/responses": responses(),
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		require.Len(t, first.GetOperations(), 99)
		assert.False(t, first.GetComplete())
		event := first.GetOperations()[0].GetEvent()
		assert.Equal(t, messageID, event.GetMessageId())
		assert.Equal(t, "laura@example.com", event.GetEmail())
		assert.Equal(t, "Form Submitted", event.GetTrack().GetAction())
		assert.Nil(t, event.GetTrack().GetConsentSubmission())
		second := read(t, executor, first.GetCheckpoint())
		assert.Equal(t, url.Values{"before": {"older97"}, "page_size": {"100"}}, s.queries[len(s.queries)-1])
		// The fixture repeats its page, so the cursor stands. The next form follows the last page.
		s.answers["GET /forms/lT4Z3j/responses"] = responses()
		third := read(t, executor, second.GetCheckpoint())
		last := read(t, executor, third.GetCheckpoint())
		assert.False(t, third.GetComplete())
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetOperations())
	})
}

func TestAResponseNoEventCanBeMadeOfIsNamedAsSkipped(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			"GET /forms/lT4Z3j": form, "GET /forms/lT4Z3j/responses": responses(
				item("nameless", "2018-01-18T18:17:02Z"),
				item("undated", "", emailAnswer),
				// Past the window, so the read is not about it.
				item("later", "2018-01-19T00:00:00Z")),
			"GET /forms/plain":           plain(emailField, object{"id": "Friend", "type": "email"}),
			"GET /forms/plain/responses": responses(item("two", "2018-01-18T18:17:02Z", emailAnswer)),
		})
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, nil)
		var got []string
		for _, operation := range append(first.GetOperations(), read(t, executor, first.GetCheckpoint()).GetOperations()...) {
			got = append(got, operation.GetSkipped().GetExternalId()+" "+operation.GetSkipped().GetReason().String())
		}
		assert.Equal(t, []string{
			"nameless SKIPPED_RECORD_REASON_INVALID", "undated SKIPPED_RECORD_REASON_INVALID", "two SKIPPED_RECORD_REASON_UNREPRESENTABLE",
		}, got)
	})
}

func TestAThrottledImportIsReadAgain(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{"GET /forms/lT4Z3j": form})
		s.status["GET /forms/lT4Z3j/responses"] = []int{http.StatusTooManyRequests}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		page := read(t, executor, nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, page.GetIssue().GetKind())
		assert.Empty(t, page.GetCheckpoint())
	})
}

func TestAnImportOfAFormThatIsGoneAsksForTheForms(t *testing.T) {
	each(t, func() *service { return open(nil) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, read(t, executor, nil).GetIssue().GetKind())
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(typeform.New(&http.Client{Transport: open(map[string]string{"GET /workspaces": workspaces})})))
	integrationstest.SettingsVersions(t, registry, typeform.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: typeform.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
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
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, len(page.GetCheckpoint()) != 0)
			})
		})
	}
}
