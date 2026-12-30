package webflow_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	"github.com/getsphericon/integrations/providers/webflow"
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
	queries []string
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
	s.queries = append(s.queries, req.URL.RawQuery)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies[call] = string(body)
	}
	status, answer := http.StatusNotFound, `{}`
	if known, ok := s.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := s.status[call]; set != 0 {
		status, answer = set, `{"code":"`+s.refusal+`","message":"private-value"}`
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusFound {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func open(answers map[string]string) *service {
	return &service{answers: answers, status: map[string]int{}, bodies: map[string]string{}}
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			if err := registry.Register(webflow.New(&http.Client{Transport: s})); err != nil {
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
	sitesCall = "GET /sites"
	formsCall = "GET /sites/" + site + "/forms"
	hooksCall = "GET /sites/" + site + "/webhooks"
	makeCall  = "POST /sites/" + site + "/webhooks"
	sites     = `{"sites":[{"id":"` + site + `"}]}`
)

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

const data = `{"email":"laura@example.com","First Name":"private-value","Friend":"private-value","Phone Number":15550000000,
	"Seats":"3","Member number":"1234567","Door code":"4321","PIN":true,"my diagnosis is private":"true","Updates":"true","Pin":"9999"}`

const properties = `{"answers":{"Seats":3,"Updates":true},"formId":"4e038d2c-6a1e-4953-7be9-a59a2b453177",` +
	`"formTitle":"Contact Us","responseId":"6321ca84df3949bfc6752327"}`

func payload(data string) string {
	return `{"triggerType":"form_submission","payload":{"name":"Contact Us","siteId":"` + site + `","data":` + data + `,
		"submittedAt":"2022-09-14T12:35:16.117Z","id":"6321ca84df3949bfc6752327","formId":"65429eadebe8a9f3a30f62d0",
		"formElementId":"4e038d2c-6a1e-4953-7be9-a59a2b453177"}}`
}

func signedAt(body string, at time.Time) *v1.VerifyCallbackRequest {
	timestamp := strconv.FormatInt(at.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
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
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func resolve(t *testing.T, executor integrations.Executor, account string, ref *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	reply := callback(t, executor, signed(body))
	refs := reply.GetBusinessEvents().GetNotificationReferences()
	if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(refs) != 1 {
		t.Fatalf("reply = %v", reply)
	}
	return refs[0]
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

func TestASubmissionIsAnEventAboutItsOneEmail(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor, payload(data))
		if len(s.sent) != 0 || ref.GetDeliveryId() != "submission:6321ca84df3949bfc6752327" || ref.GetPerson().GetEmail() != "laura@example.com" ||
			strings.Contains(string(ref.GetFacts()), "private-value") {
			t.Fatalf("ref = %v after %v", ref, s.sent)
		}
		for _, private := range []string{"15550000000", "1234567", "4321", "9999"} {
			if strings.Contains(string(ref.GetFacts()), private) {
				t.Errorf("facts = %s", ref.GetFacts())
			}
		}
		items := resolve(t, executor, site, ref).GetOperations().GetItems()
		if len(items) != 2 {
			t.Fatalf("items = %v", items)
		}
		identify, track := items[0], items[1]
		if identify.GetMessageId() != ref.GetDeliveryId() || track.GetMessageId() != ref.GetDeliveryId() || track.GetUserId() != "" ||
			track.GetEmail() != "laura@example.com" || track.GetOccurredAt().GetSeconds() != 1663158916 ||
			track.GetTrack().GetAction() != "Form Submitted" || track.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("items = %v", items)
		}
		if got := object(t, identify.GetIdentify().GetTraitsJson()); got != `{"email":"laura@example.com"}` {
			t.Errorf("traits = %s", got)
		}
		if got := object(t, track.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("properties = %s", got)
		}
		if again := reference(t, executor, payload(data)); again.GetDeliveryId() != ref.GetDeliveryId() {
			t.Fatalf("retry = %v", again)
		}
	})
}

func TestAnAddressInAFieldThatAsksForNoneNamesNobody(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, _ *service) {
		ref := reference(t, executor, payload(`{"Friend":"friend@example.com"}`))
		items := resolve(t, executor, site, ref).GetOperations().GetItems()
		if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
			t.Fatalf("items = %v", items)
		}
	})
}

func TestASubmissionThatNamesNoOnePersonIsIgnored(t *testing.T) {
	for name, body := range map[string]string{
		"two addresses":      payload(`{"email":"laura@example.com","Friend":"friend@example.com"}`),
		"no address":         payload(`{"email":"","Note":"write to laura@example.com"}`),
		"no submission time": strings.ReplaceAll(payload(data), `"submittedAt":"2022-09-14T12:35:16.117Z",`, ""),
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
	body := payload(data)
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
		"stale":       {signedAt(body, time.Now().Add(-6*time.Minute)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":    {signed("{"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no ids":      {signed(`{"triggerType":"form_submission","payload":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"other event": {signed(`{"triggerType":"site_publish","payload":{}}`), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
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

func TestAResolveThatCannotReadTheFormSaysWhy(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: forms}) }, func(t *testing.T, executor integrations.Executor, s *service) {
		ref := reference(t, executor, payload(data))
		if reply := resolve(t, executor, "another", ref); reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
			t.Fatalf("another site: %v", reply)
		}
		// The site's list is not found by a token of another site.
		s.status[formsCall] = http.StatusNotFound
		if reply := resolve(t, executor, site, ref); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Fatalf("not found: %v", reply)
		}
		for status, code := range map[int]string{http.StatusForbidden: "", http.StatusUnauthorized: "missing_scopes"} {
			s.status[formsCall], s.refusal = status, code
			if reply := resolve(t, executor, site, ref); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Fatalf("without the scope: %v", reply)
			}
		}
		s.refusal = ""
		s.status[formsCall] = 0
		s.answers[formsCall] = `{"forms":[],"pagination":{"total":0}}`
		if reply := resolve(t, executor, site, ref); reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Fatalf("no form: %v", reply)
		}
	})
}

func check(t *testing.T, executor integrations.Executor, account string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestConnectionIsNamedByTheSite(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{sitesCall: sites, formsCall: forms})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, "")
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != site ||
			report.GetSubscriptionTopics()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatalf("report = %v", report)
		}
		s.answers[sitesCall] = `{"sites":[{"id":"other"},{"id":"` + site + `"}]}`
		if report := check(t, executor, site); report.GetAccountId() != site {
			t.Fatalf("report = %v", report)
		}
		if report := check(t, executor, ""); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("report = %v", report)
		}
		s.answers[sitesCall] = sites
		s.status[formsCall], s.refusal = http.StatusForbidden, "missing_scopes"
		if topic := check(t, executor, "").GetSubscriptionTopics()[0]; topic.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Fatalf("topic = %v", topic)
		}
	})
}

func TestARefusedCheckSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		issue  v1.IssueKind
	}{
		{http.StatusUnauthorized, "not_authorized", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{http.StatusUnauthorized, "missing_scopes", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{http.StatusNotFound, "", v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
	} {
		each(t, func() *service {
			s := open(nil)
			s.status[sitesCall], s.refusal = tc.status, tc.code
			return s
		}, func(t *testing.T, executor integrations.Executor, s *service) {
			if report := check(t, executor, ""); report.GetIssue().GetKind() != tc.issue || len(s.sent) != 1 {
				t.Fatalf("%d: report = %v after %v", tc.status, report, s.sent)
			}
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, TopicId: "submissions",
		Url: address, Active: active, VerificationSettings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func hooks(entries ...string) string { return `{"webhooks":[` + strings.Join(entries, ",") + `]}` }

func hook(id, to string) string {
	return `{"id":"` + id + `","triggerType":"form_submission","url":"` + to + `"}`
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
			makeCall:                `{"id":"new","secretKey":"` + secret + `"}`,
			"DELETE /webhooks/old":  ``,
			"DELETE /webhooks/new":  ``,
			"DELETE /webhooks/copy": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := subscribe(t, executor, true, nil)
		if reply.GetIssue().GetKind() != 0 || reply.GetVerificationSettings()["webhookSecret"] != secret || reply.GetVerificationSettings()["webhookId"] != "new" {
			t.Fatalf("reply = %v", reply)
		}
		if got := changes(s); !slices.Equal(got, []string{makeCall, "DELETE /webhooks/old"}) {
			t.Fatalf("changes = %v", got)
		}
		if got, want := strings.TrimSpace(s.bodies[makeCall]), `{"triggerType":"form_submission","url":"`+address+`"}`; got != want {
			t.Errorf("body = %s", got)
		}
		s.sent, s.answers[hooksCall] = nil, hooks(hook("new", address), hook("copy", address))
		again := subscribe(t, executor, true, reply.GetVerificationSettings())
		if again.GetVerificationSettings()["webhookSecret"] != secret || !slices.Equal(changes(s), []string{"DELETE /webhooks/copy"}) {
			t.Fatalf("again = %v after %v", again, s.sent)
		}
		s.sent = nil
		if reply := subscribe(t, executor, false, again.GetVerificationSettings()); reply.GetIssue().GetKind() != 0 ||
			!slices.Equal(changes(s), []string{"DELETE /webhooks/copy", "DELETE /webhooks/new"}) {
			t.Fatalf("off = %v after %v", reply, s.sent)
		}
	})
}

// An address is the subscription's own, so a webhook of another trigger to it is removed too.
func TestAWebhookOfAnotherTriggerAtTheAddressIsRemoved(t *testing.T) {
	each(t, func() *service {
		return open(map[string]string{
			hooksCall:                hooks(strings.Replace(hook("other", address), "form_submission", "page_created", 1)),
			makeCall:                 `{"id":"new","secretKey":"` + secret + `"}`,
			"DELETE /webhooks/other": ``,
		})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		if reply := subscribe(t, executor, true, nil); reply.GetIssue().GetKind() != 0 ||
			!slices.Equal(changes(s), []string{makeCall, "DELETE /webhooks/other"}) {
			t.Fatalf("reply = %v after %v", reply, s.sent)
		}
	})
}

func TestASubscriptionThatCannotBeMadeSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		call   string
		status int
		issue  v1.IssueKind
	}{
		"another site":   {hooksCall, http.StatusNotFound, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a wrong token":  {hooksCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"not allowed":    {makeCall, http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"forbidden":      {makeCall, http.StatusForbidden, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"not published":  {makeCall, http.StatusConflict, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":      {makeCall, http.StatusTooManyRequests, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"no secret made": {"", 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := open(map[string]string{hooksCall: hooks(), makeCall: `{"id":"new"}`, "DELETE /webhooks/new": ``})
				if tc.status != 0 {
					s.status[tc.call] = tc.status
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				if reply := subscribe(t, executor, true, nil); reply.GetIssue().GetKind() != tc.issue {
					t.Fatalf("reply = %v", reply)
				}
			})
		})
	}
}

func submission(id, submitted, data string) string {
	return `{"id":"` + id + `","dateSubmitted":"` + submitted + `","formResponse":` + data + `}`
}

func submissions(items ...string) string {
	return `{"formSubmissions":[` + strings.Join(items, ",") + `],"pagination":{"total":` + strconv.Itoa(len(items)) + `}}`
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
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestPastSubmissionsAreImportedUnderTheIdsOfLiveOnes(t *testing.T) {
	full := []string{
		submission("6321ca84df3949bfc6752327", "2022-09-14T12:35:16.117Z", data),
		submission("atBound", "2023-01-01T00:00:00Z", data),
		submission("two", "2022-09-14T12:35:16Z", `{"email":"laura@example.com","Friend":"friend@example.com"}`),
		submission("friend", "2022-09-14T12:35:16Z", `{"Friend":"friend@example.com"}`),
	}
	for i := len(full); i < 100; i++ {
		full = append(full, submission("later"+strconv.Itoa(i), "2024-01-01T00:00:00Z", data))
	}
	each(t, func() *service {
		return open(map[string]string{formsCall: forms, firstCall: submissions(full...), secondCall: submissions()})
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, nil)
		if len(first.GetOperations()) != 3 || first.GetComplete() || s.queries[len(s.queries)-1] != "limit=100&offset=0" {
			t.Fatalf("page = %v", first)
		}
		event := first.GetOperations()[0].GetEvent()
		if event.GetMessageId() != "submission:6321ca84df3949bfc6752327" || event.GetEmail() != "laura@example.com" ||
			event.GetOccurredAt().GetSeconds() != 1663158916 || event.GetTrack().GetConsentSubmission() != nil {
			t.Fatalf("event = %v", event)
		}
		if got := object(t, event.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("properties = %s", got)
		}
		if two, friend := first.GetOperations()[1].GetSkipped(), first.GetOperations()[2].GetSkipped(); two.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE ||
			friend.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
			t.Fatalf("skipped = %v, %v", two, friend)
		}
		s.answers[firstCall] = submissions()
		s.answers["GET /forms/65429eadebe8a9f3a30f62d0"] = `{"id":"65429eadebe8a9f3a30f62d0","siteId":"` + site + `","displayName":"Contact Us","fields":{"a":{"displayName":"email","type":"Email"}}}`
		s.answers["GET /forms/75429eadebe8a9f3a30f62d0"] = `{"id":"75429eadebe8a9f3a30f62d0","siteId":"` + site + `","fields":{}}`
		s.sent = nil
		second := read(t, executor, first.GetCheckpoint())
		if s.queries[len(s.queries)-1] != "limit=100&offset=100" || second.GetComplete() {
			t.Fatalf("query = %v", s.queries)
		}
		// The list of forms is not read again.
		if slices.Contains(s.sent, formsCall) {
			t.Fatalf("sent = %v", s.sent)
		}
		last := read(t, executor, second.GetCheckpoint())
		if !last.GetComplete() || s.sent[len(s.sent)-1] != secondCall {
			t.Fatalf("last = %v after %v", last, s.sent)
		}
		// A form deleted since gives way to the next.
		if page := read(t, executor, []byte(`{"f":"70000000","o":100}`)); !page.GetComplete() || s.queries[len(s.queries)-1] != "limit=100&offset=0" {
			t.Fatalf("page = %v after %v", page, s.queries)
		}
	})
}

func TestARefusedImportSaysWhy(t *testing.T) {
	each(t, func() *service {
		s := open(map[string]string{formsCall: forms})
		s.status[firstCall] = http.StatusForbidden
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		page := read(t, executor, nil)
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || len(page.GetCheckpoint()) != 0 || len(s.sent) != 2 {
			t.Fatalf("page = %v after %v", page, s.sent)
		}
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
		var all []string
		for i := offset; i < min(offset+100, m.total); i++ {
			all = append(all, fmt.Sprintf(`{"id":"f%05d","fields":{}}`, i))
		}
		body = fmt.Sprintf(`{"forms":[%s],"pagination":{"total":%d}}`, strings.Join(all, ","), m.total)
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
		if err != nil || page.GetIssue().GetKind() != 0 || len(page.GetCheckpoint()) > 8192 {
			t.Fatalf("page %d = %v, %v", pages, page, err)
		}
		pages++
		if page.GetComplete() {
			break
		}
		request.Checkpoint = page.GetCheckpoint()
	}
	// The list of 13 pages is read once for every 101 forms.
	if pages != 1205 || service.lists.Load() != 12*13 {
		t.Fatalf("%d pages, %d list calls", pages, service.lists.Load())
	}
}

func TestAListOfFormsPastTheBoundIsAnErrorAndNoEnd(t *testing.T) {
	adapter := webflow.New(&http.Client{Transport: &many{total: 10001}})
	page, err := adapter.ImportStreams.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: webflow.SettingsVersion, Id: site, Access: integrations.ByCredentials(credentials)}, StreamId: "submissions",
		SyncMode: "backfill",
	})
	if err == nil {
		t.Fatalf("page = %v", page)
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	s := open(map[string]string{sitesCall: sites, formsCall: forms})
	if err := registry.Register(webflow.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, webflow.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: webflow.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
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
					if page.GetIssue().GetKind() != test.want || page.GetComplete() || (len(page.GetCheckpoint()) != 0) != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
						t.Errorf("page = %v", page)
					}
				})
		})
	}
}

func TestAListOfFormsWithoutItsListIsNoEnd(t *testing.T) {
	each(t, func() *service { return open(map[string]string{formsCall: `{"pagination":{"total":0}}`}) },
		func(t *testing.T, executor integrations.Executor, _ *service) {
			if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
				t.Errorf("page = %v", page)
			}
		})
}
