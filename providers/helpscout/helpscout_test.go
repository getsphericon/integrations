package helpscout_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/helpscout"
)

const (
	address   = "https://example.com/hook"
	token     = "POST /v2/oauth2/token"
	me        = "GET /v2/users/me"
	customers = "GET /v3/customers"
	list      = "GET /v2/webhooks"
	secret    = "example-signing-secret"
)

var credentials = map[string]string{"appId": "example-app-id", "appSecret": "example-app-secret"}

// api answers Help Scout as documented and keeps what it was sent.
type api struct {
	answers map[string]string
	status  map[string]int
	sent    []string
	queries []string
	bodies  map[string]string
}

func (a *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.helpscout.net" {
		return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
	}
	call := req.Method + " " + req.URL.Path
	if call != token && req.Header.Get("Authorization") != "Bearer example-token" {
		return nil, fmt.Errorf("unexpected token")
	}
	a.sent = append(a.sent, call)
	a.queries = append(a.queries, req.URL.RawQuery)
	if a.bodies == nil {
		a.bodies = map[string]string{}
	}
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		a.bodies[call] = string(body)
	}
	status, answer := http.StatusOK, `{}`
	switch {
	case call == token:
		answer = `{"token_type":"bearer","access_token":"example-token","expires_in":172800}`
	case req.Method == http.MethodPost:
		status, answer = http.StatusCreated, ""
	case req.Method == http.MethodPut, req.Method == http.MethodDelete:
		status, answer = http.StatusNoContent, ""
	}
	if known, ok := a.answers[call]; ok {
		answer = known
	}
	if set := a.status[call]; set != 0 {
		status = set
	}
	header := http.Header{}
	if status == http.StatusFound {
		header.Set("Location", "https://example.com/elsewhere")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an API of its own.
func each(t *testing.T, open func() *api, run func(t *testing.T, executor integrations.Executor, a *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := open()
			registry := registryOf(t, a)
			if mode == "grpc" {
				run(t, integrationstest.Remote(t, registry), a)
				return
			}
			run(t, registry, a)
		})
	}
}

func registryOf(t *testing.T, a *api) *integrations.Registry {
	t.Helper()
	registry := integrations.NewRegistry()
	if err := registry.Register(helpscout.New(&http.Client{Transport: a})); err != nil {
		t.Fatal(err)
	}
	return registry
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, Credentials: account,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		status       map[string]int
		issue, topic v1.IssueKind
	}{
		"all access":      {},
		"a wrong secret":  {status: map[string]int{token: 401}, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a wrong grant":   {status: map[string]int{token: 400}, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no directory":    {status: map[string]int{customers: 403}, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"an inactive one": {status: map[string]int{me: 401}, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":       {status: map[string]int{token: 429}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"not found":       {status: map[string]int{me: 404}, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"down":            {status: map[string]int{me: 503}, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"a redirect":      {status: map[string]int{token: 302}, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"no webhooks":     {status: map[string]int{list: 403}, topic: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				return &api{answers: map[string]string{me: `{"id":4,"companyId":77}`}, status: test.status}
			},
				func(t *testing.T, executor integrations.Executor, a *api) {
					report := check(t, executor, credentials)
					if report.GetIssue().GetKind() != test.issue || (test.issue == 0) != (report.GetAccountId() == "77") {
						t.Fatalf("report = %v", report)
					}
					if test.issue == 0 && report.GetSubscriptionTopics()[0].GetIssue().GetKind() != test.topic {
						t.Errorf("topics = %v", report.GetSubscriptionTopics())
					}
					if body := a.bodies[token]; !strings.Contains(body, `"grant_type":"client_credentials"`) || !strings.Contains(body, `"client_id":"example-app-id"`) {
						t.Errorf("token request = %s", body)
					}
				})
		})
	}
}

func TestAnAnswerThatIsNoJSONIsAnError(t *testing.T) {
	each(t, func() *api { return &api{answers: map[string]string{me: `<html>example-token`}} },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			_, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, Credentials: credentials,
			})
			if err == nil || strings.Contains(err.Error(), "example-") {
				t.Errorf("error = %v", err)
			}
		})
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, AccountId: "77", StreamId: "customers", SyncMode: "all",
		Credentials: credentials, Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCustomersAreReadToTheEnd(t *testing.T) {
	first := fixture(t, "customers.json")
	each(t, func() *api { return &api{answers: map[string]string{customers: first}} },
		func(t *testing.T, executor integrations.Executor, a *api) {
			page := read(t, executor, "", nil)
			if page.GetComplete() || string(page.GetCheckpoint()) != "eyJpZCI6MTAzfQ==" || len(page.GetOperations()) != 4 || a.queries[1] != "" {
				t.Fatalf("page = %v after %q", page, a.queries)
			}
			ada, bob := page.GetOperations()[0].GetCustomer(), page.GetOperations()[1].GetCustomer()
			if ada.GetExternalId() != "100" || ada.GetEmail() != "ada@example.com" || ada.GetPhone() != "+442079460958" || ada.GetFirstName() != "Ada" ||
				ada.GetLastName() != "Lovelace" || ada.GetEmailSubscription() != nil || len(ada.GetProperties()) != 0 {
				t.Errorf("ada = %v", ada)
			}
			if bob.GetEmail() != "" || bob.GetPhone() != "+12025550143" {
				t.Errorf("bob = %v", bob)
			}
			if skipped := page.GetOperations()[2].GetSkipped(); skipped.GetExternalId() != "102" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
				t.Errorf("skipped = %v", skipped)
			}
			a.answers[customers] = `{"_embedded":{"customers":[]},"_links":{}}`
			last := read(t, executor, string(page.GetCheckpoint()), nil)
			if !last.GetComplete() || len(last.GetCheckpoint()) != 0 || a.queries[3] != "cursor=eyJpZCI6MTAzfQ%3D%3D" {
				t.Errorf("last = %v after %q", last, a.queries)
			}
		})
}

func TestAWindowBoundsTheRead(t *testing.T) {
	page := fixture(t, "customers.json")
	each(t, func() *api { return &api{answers: map[string]string{customers: page}} },
		func(t *testing.T, executor integrations.Executor, a *api) {
			got := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"})
			// The one changed at the end of the period is left for the next.
			if len(got.GetOperations()) != 3 || a.queries[1] != "modifiedSince=2026-12-01T09%3A59%3A59Z" {
				t.Errorf("page = %v after %q", got, a.queries)
			}
			if issue := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z"}).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Errorf("issue = %v", issue)
			}
		})
}

func TestARefusedReadIsAnIssue(t *testing.T) {
	for status, want := range map[int]v1.IssueKind{
		302: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 401: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, 404: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		429: v1.IssueKind_ISSUE_KIND_THROTTLED, 500: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *api { return &api{status: map[string]int{customers: status}} },
			func(t *testing.T, executor integrations.Executor, a *api) {
				if page := read(t, executor, "", nil); page.GetIssue().GetKind() != want || page.GetComplete() || len(a.sent) != 2 {
					t.Errorf("%d: page = %v after %v", status, page, a.sent)
				}
			})
	}
}

func deliver(t *testing.T, executor integrations.Executor, key, event, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	reply, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "X-HelpScout-Signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "X-HelpScout-Event", Values: [][]byte{[]byte(event)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestAConversationIsOpenedAndClosed(t *testing.T) {
	body := fixture(t, "conversation.json")
	for event, want := range map[string]struct{ action, id, at string }{
		"convo.created": {"Conversation Opened", "help-scout:123:opened", "2026-12-01T10:00:00Z"},
		"convo.status":  {"Conversation Closed", "help-scout:123:closed:1796220443", "2026-12-02T14:07:23Z"},
	} {
		each(t, func() *api { return &api{} }, func(t *testing.T, executor integrations.Executor, a *api) {
			reply := deliver(t, executor, secret, event, body)
			items := reply.GetBusinessEvents().GetOperations()
			if len(items) != 2 || reply.GetBusinessEvents().GetDeliveryId() != want.id || len(a.sent) != 0 {
				t.Fatalf("reply = %v", reply)
			}
			var traits, properties map[string]string
			_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
			_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
			if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada lastName:Lovelace]" || items[0].GetUserId() != "" ||
				items[1].GetTrack().GetAction() != want.action || fmt.Sprint(properties) != "map[channel:email conversationId:123]" ||
				items[1].GetMessageId() != want.id || items[1].GetOccurredAt().AsTime().Format(time.RFC3339) != want.at ||
				strings.Contains(reply.String(), "private") {
				t.Errorf("items = %v", items)
			}
			if again := deliver(t, executor, secret, event, body); again.GetBusinessEvents().GetDeliveryId() != want.id {
				t.Errorf("retry = %v", again)
			}
		})
	}
}

// Help Scout's description of the webhook names the person "customer", and that of the conversation "primaryCustomer".
func TestTheCustomerIsReadUnderEitherName(t *testing.T) {
	body := strings.Replace(fixture(t, "conversation.json"), `"primaryCustomer"`, `"customer"`, 1)
	each(t, func() *api { return &api{} }, func(t *testing.T, executor integrations.Executor, _ *api) {
		items := deliver(t, executor, secret, "convo.created", body).GetBusinessEvents().GetOperations()
		if len(items) != 2 || !strings.Contains(string(items[0].GetIdentify().GetTraitsJson()), "ada@example.com") {
			t.Errorf("items = %v", items)
		}
	})
}

func TestAReopeningIsNotTakenForTheClosingItFollows(t *testing.T) {
	closed := fixture(t, "conversation.json")
	reopened := strings.Replace(closed, `"status": "closed"`, `"status": "active"`, 1)
	each(t, func() *api { return &api{} }, func(t *testing.T, executor integrations.Executor, _ *api) {
		first := deliver(t, executor, secret, "convo.status", reopened).GetBusinessEvents().GetDeliveryId()
		if second := deliver(t, executor, secret, "convo.status", closed).GetBusinessEvents().GetDeliveryId(); first == second {
			t.Errorf("both deliveries are %q", first)
		}
	})
}

// The person of each documented shape: the conversation of the API, and the one Help Scout's
// description of the webhook shows.
func TestThePersonOfEachDocumentedShape(t *testing.T) {
	shown := fixture(t, "webhook_conversation.json")
	withoutEmail := func(body, after string) string {
		return strings.Replace(body, after+`,
    "email": "vbear@example.com",`, after+",", 1)
	}
	phoneOnly := withoutEmail(shown, `"lastName": "Bear"`)
	for name, test := range map[string]struct{ body, traits, phone string }{
		"the API's":     {fixture(t, "conversation.json"), "map[email:ada@example.com firstName:Ada lastName:Lovelace]", ""},
		"the webhook's": {shown, "map[email:vbear@example.com firstName:Vernon lastName:Bear]", ""},
		"by phone":      {phoneOnly, "map[firstName:Vernon lastName:Bear phone:800-555-1212]", "800-555-1212"},
		"by nothing":    {strings.Replace(phoneOnly, `"phone": "800-555-1212"`, `"phone": null`, 1), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return &api{} }, func(t *testing.T, executor integrations.Executor, _ *api) {
				items := deliver(t, executor, secret, "convo.created", test.body).GetBusinessEvents().GetOperations()
				if test.traits == "" {
					if len(items) != 1 || items[0].GetIgnore() == nil {
						t.Errorf("items = %v", items)
					}
					return
				}
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				var traits map[string]string
				_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
				if fmt.Sprint(traits) != test.traits || items[0].GetPhone() != test.phone || items[1].GetPhone() != test.phone ||
					items[1].GetTrack().GetAction() != "Conversation Opened" {
					t.Errorf("items = %v", items)
				}
			})
		})
	}
}

// A next link that leads to the page just read would be read forever.
func TestARepeatedCursorIsAnError(t *testing.T) {
	page := fixture(t, "customers.json")
	each(t, func() *api { return &api{answers: map[string]string{customers: page}} },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			_, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
				ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, AccountId: "77", StreamId: "customers", SyncMode: "all",
				Credentials: credentials, Checkpoint: []byte("eyJpZCI6MTAzfQ=="),
			})
			if err == nil {
				t.Error("no error")
			}
		})
}

func TestWhichEventsAreReported(t *testing.T) {
	body := fixture(t, "conversation.json")
	replaced := func(old, new string) string { return strings.Replace(body, old, new, 1) }
	verified, unsupported := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	unauthentic, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	for name, test := range map[string]struct {
		key, event, body string
		outcome          v1.CallbackOutcome
		ignored          bool
	}{
		"forged":               {"guess", "convo.created", body, unauthentic, false},
		"another event":        {secret, "convo.merged", body, unsupported, false},
		"a test":               {secret, "helpscout.test", `{}`, unsupported, false},
		"no event":             {secret, "", body, malformed, false},
		"not JSON":             {secret, "convo.created", `conversation`, malformed, false},
		"no id":                {secret, "convo.created", `{}`, malformed, false},
		"reopened":             {secret, "convo.status", replaced(`"status": "closed"`, `"status": "active"`), verified, true},
		"spam":                 {secret, "convo.created", replaced(`"status": "closed"`, `"status": "spam"`), verified, true},
		"deleted":              {secret, "convo.status", replaced(`"published"`, `"deleted"`), verified, true},
		"a draft":              {secret, "convo.created", replaced(`"state": "published"`, `"isDraft": true`), verified, true},
		"a draft, as a string": {secret, "convo.created", replaced(`"state": "published"`, `"isDraft": "true"`), verified, true},
		"started by the agent": {secret, "convo.created", replaced(`"via": "customer"`, `"via": "user"`), verified, true},
		"closed, by the agent": {secret, "convo.status", replaced(`"via": "customer"`, `"via": "user"`), verified, true},
		"no email":             {secret, "convo.created", replaced(`"last": "Lovelace", "email": "ada@example.com"`, `"last": "Lovelace"`), verified, true},
		"no time of closing":   {secret, "convo.status", replaced(`"closedAt"`, `"other"`), verified, true},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return &api{} }, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := deliver(t, executor, test.key, test.event, test.body)
				items := reply.GetBusinessEvents().GetOperations()
				if reply.GetOutcome() != test.outcome || test.ignored != (len(items) == 1 && items[0].GetIgnore() != nil) || !test.ignored && len(items) != 0 {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: helpscout.ID, SettingsVersion: helpscout.SettingsVersion, AccountId: "77", TopicId: "conversations",
		Url: address, Active: active, Credentials: credentials, VerificationSettings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func webhooks(total int, hooks ...string) string {
	return fmt.Sprintf(`{"_embedded":{"webhooks":[%s]},"page":{"number":1,"totalPages":%d}}`, strings.Join(hooks, ","), total)
}

func webhook(id int, url, state string) string {
	return fmt.Sprintf(`{"id":%d,"url":%q,"state":%q}`, id, url, state)
}

func TestASubscriptionCreatesAWebhookWithASecret(t *testing.T) {
	each(t, func() *api {
		return &api{answers: map[string]string{list: webhooks(1, webhook(9, "https://example.com/other", "enabled"))}}
	},
		func(t *testing.T, executor integrations.Executor, a *api) {
			response := subscribe(t, executor, true, nil)
			made := response.GetVerificationSettings()["signingSecret"]
			if response.GetIssue().GetKind() != 0 || made == "" || len(made) > 40 || !slices.Equal(a.sent, []string{token, list, "POST /v2/webhooks"}) {
				t.Fatalf("response = %v after %v", response, a.sent)
			}
			want := fmt.Sprintf(`{"url":%q,"events":["convo.created","convo.status"],"secret":%q,"payloadVersion":"V3","label":"Sphericon"}`, address, made)
			if a.bodies["POST /v2/webhooks"] != want {
				t.Errorf("body = %s", a.bodies["POST /v2/webhooks"])
			}
		})
}

func TestARepeatKeepsOneWebhookAndItsSecret(t *testing.T) {
	hooks := webhooks(1, webhook(5, address, "disabled"), webhook(6, address, "enabled"), webhook(7, address, "enabled"))
	each(t, func() *api { return &api{answers: map[string]string{list: hooks}} },
		func(t *testing.T, executor integrations.Executor, a *api) {
			response := subscribe(t, executor, true, map[string]string{"signingSecret": secret})
			want := []string{token, list, "DELETE /v2/webhooks/5", "DELETE /v2/webhooks/7", "PUT /v2/webhooks/6"}
			if response.GetIssue().GetKind() != 0 || response.GetVerificationSettings()["signingSecret"] != secret || !slices.Equal(a.sent, want) ||
				!strings.Contains(a.bodies["PUT /v2/webhooks/6"], secret) {
				t.Errorf("response = %v after %v", response, a.sent)
			}
		})
}

func TestTurningASubscriptionOffRemovesTheWebhooksOfItsAddress(t *testing.T) {
	// One webhook to a page.
	each(t, func() *api {
		return &api{answers: map[string]string{list: webhooks(2, webhook(5, address, "enabled"))}, status: map[string]int{"DELETE /v2/webhooks/5": 404}}
	}, func(t *testing.T, executor integrations.Executor, a *api) {
		response := subscribe(t, executor, false, nil)
		if response.GetIssue().GetKind() != 0 || len(response.GetVerificationSettings()) != 0 || a.queries[1] != "page=1" || a.queries[2] != "page=2" {
			t.Errorf("response = %v after %v %v", response, a.sent, a.queries)
		}
	})
}

func TestARefusedSubscriptionIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		call   string
		status int
		issue  v1.IssueKind
		secret bool
	}{
		"a wrong secret":  {token, 401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, false},
		"no right":        {list, 403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, false},
		"a bad address":   {"POST /v2/webhooks", 400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, true},
		"a throttled one": {"POST /v2/webhooks", 429, v1.IssueKind_ISSUE_KIND_THROTTLED, true},
		"a redirect":      {"POST /v2/webhooks", 302, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, true},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api {
				return &api{answers: map[string]string{list: webhooks(0)}, status: map[string]int{test.call: test.status}}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				response := subscribe(t, executor, true, nil)
				if response.GetIssue().GetKind() != test.issue || test.secret != (response.GetVerificationSettings()["signingSecret"] != "") {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := registryOf(t, &api{answers: map[string]string{me: `{"companyId":77}`}})
	integrationstest.SettingsVersions(t, registry, helpscout.ID,
		func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
			if report := check(t, executor, example.Account); report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v", report)
			}
		})
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := helpscout.New(nil).VerifyCallback(ctx, &v1.VerifyCallbackRequest{}); err == nil {
		t.Error("no error")
	}
}
