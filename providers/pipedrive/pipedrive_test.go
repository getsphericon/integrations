package pipedrive_test

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/pipedrive"
)

const password = "a-long-random-password"

// company answers "METHOD /path" and keeps the requests it was sent.
type company struct {
	answers map[string]string
	status  map[string]int
	html    bool
	// refused is a cursor the service does not take.
	refused string
	sent    []string
	bodies  []string
	queries map[string]string
}

func (c *company) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.pipedrive.com" || req.Header.Get("X-Api-Token") != "example-api-token" {
		return nil, fmt.Errorf("unexpected host or token")
	}
	call := req.Method + " " + req.URL.Path
	c.sent = append(c.sent, call)
	if c.queries == nil {
		c.queries = map[string]string{}
	}
	c.queries[call] = req.URL.RawQuery
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		c.bodies = append(c.bodies, string(body))
	}
	status, answer := http.StatusNotFound, `{"success":false}`
	if known, ok := c.answers[call]; ok {
		status, answer = http.StatusOK, known
	}
	if set := c.status[call]; set != 0 {
		status = set
	}
	if c.refused != "" && req.URL.Query().Get("cursor") == c.refused {
		status, answer = http.StatusBadRequest, `{"success":false}`
	}
	header := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	if c.html {
		header.Set("Content-Type", "text/html")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a company of its own.
func each(t *testing.T, open func() *company, run func(t *testing.T, executor integrations.Executor, c *company)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			c := open()
			registry := executor.NewRegistry()
			if err := registry.Register(pipedrive.New(&http.Client{Transport: c})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, c)
		})
	}
}

var token = map[string]string{"apiToken": "example-api-token"}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)}, StreamId: "persons", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

const customFields = `{"field_name":"Lead Source","field_code":"9dc80c50d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Budget (yearly)","field_code":"aaaa1150d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Интересы","field_code":"bbbb2250d78a15643bfc4ca79d76156a73a1ca0e","is_custom_field":true},
	{"field_name":"Name","field_code":"name","is_custom_field":false}`

func TestAPersonIsReadWithTheirFields(t *testing.T) {
	each(t, func() *company {
		return &company{answers: map[string]string{
			"GET /api/v2/personFields": `{"data":[` + customFields + `]}`,
			"GET /api/v2/persons": `{"data":[
				{"id":7,"first_name":"Ada","last_name":"Lovelace","owner_id":3,
				 "emails":[{"value":"old@example.com","primary":false},{"value":"ada@example.com","primary":true}],
				 "phones":[{"value":"ext. 12","primary":true},{"value":"+44 20 7946 0958","primary":false}],
				 "labels":[{"id":1,"label":"Hot"},{"id":2,"label":"VIP"}],
				 "custom_fields":{
				  "9dc80c50d78a15643bfc4ca79d76156a73a1ca0e":{"id":190,"label":"Inbound"},
				  "aaaa1150d78a15643bfc4ca79d76156a73a1ca0e":{"value":1200.5,"currency":"EUR"},
				  "bbbb2250d78a15643bfc4ca79d76156a73a1ca0e":null}},
				{"id":8,"is_deleted":true}],
				"additional_data":{"next_cursor":"next-page"}}`,
		}}
	}, func(t *testing.T, executor integrations.Executor, c *company) {
		page := read(t, executor, "this-page", nil)
		if page.GetComplete() || string(page.GetCheckpoint()) != "next-page" || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		if query := c.queries["GET /api/v2/persons"]; !strings.Contains(query, "cursor=this-page") || strings.Contains(query, "marketing_status") {
			t.Errorf("query = %s", query)
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetExternalId() != "7" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
			person.GetFirstName() != "Ada" || person.GetLastName() != "Lovelace" || person.GetEmailSubscription() != nil {
			t.Errorf("person = %v", person)
		}
		got := map[string]any{}
		for name, value := range person.GetProperties() {
			got[name] = value.AsInterface()
		}
		want := map[string]any{"custom.owner_id": "3", "custom.labels": "Hot, VIP", "custom.lead_source_9dc80c": "Inbound", "custom.budget_yearly_aaaa11": 1200.5}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("properties = %v, want %v", got, want)
		}
	})
}

func TestChangesAreBoundedByWholeSeconds(t *testing.T) {
	each(t, func() *company {
		return &company{answers: map[string]string{"GET /api/v2/personFields": `{"data":[]}`, "GET /api/v2/persons": `{"data":[]}`}}
	}, func(t *testing.T, executor integrations.Executor, c *company) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		if !page.GetComplete() {
			t.Errorf("page = %v", page)
		}
		query := c.queries["GET /api/v2/persons"]
		for _, part := range []string{"updated_since=2026-12-01T10%3A00%3A00Z", "updated_until=2026-12-01T11%3A00%3A01Z", "sort_by=update_time"} {
			if !strings.Contains(query, part) {
				t.Errorf("query %s lacks %s", query, part)
			}
		}
	})
}

func TestMarketingStatus(t *testing.T) {
	for status, want := range map[string]v1.EmailSubscriptionState{
		"subscribed": v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, "unsubscribed": v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED,
		"no_consent": 0, "archived": 0,
	} {
		each(t, func() *company {
			return &company{answers: map[string]string{
				"GET /api/v2/personFields": `{"data":[{"field_name":"Marketing status","field_code":"marketing_status","is_custom_field":false}]}`,
				"GET /api/v2/persons":      `{"data":[{"id":7,"emails":[{"value":"ada@example.com","primary":true}],"marketing_status":"` + status + `"}]}`,
			}}
		}, func(t *testing.T, executor integrations.Executor, c *company) {
			got := read(t, executor, "", nil).GetOperations()[0].GetCustomer().GetEmailSubscription()
			if got.GetState() != want || got.GetRecordedAt() != nil || !strings.Contains(c.queries["GET /api/v2/persons"], "include_fields=marketing_status") {
				t.Errorf("%s: subscription = %v", status, got)
			}
		})
	}
}

// A token that goes on after a 429 is refused with a page of HTML, which must not end an import or an
// event as a missing permission would.
func TestARefusalOfTheEdgeIsThrottling(t *testing.T) {
	const persons, person = "GET /api/v2/persons", "GET /api/v2/persons/7"
	each(t, func() *company {
		return &company{status: map[string]int{"GET /api/v2/personFields": 403, persons: 403, person: 403}, html: true}
	}, func(t *testing.T, executor integrations.Executor, _ *company) {
		if issue := read(t, executor, "", nil).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Errorf("issue = %v", issue)
		}
		reference := deliver(t, executor, password, deal("create", "open", "7", "null", 1)).GetBusinessEvents().GetNotificationReferences()[0]
		if reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)}, Reference: reference,
		}); err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || reply.GetResult() != nil {
			t.Errorf("reply = %v, %v", reply, err)
		}
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) v1.IssueKind {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)}, TopicId: "deals", Url: "https://example.com/hook",
		Active: active, VerificationSettings: map[string]string{"webhookPassword": password},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply.GetIssue().GetKind()
}

func TestDealSubscription(t *testing.T) {
	hook := func(id int, url, secret, active string) string {
		return fmt.Sprintf(`{"id":%d,"subscription_url":%q,"event_object":"deal","is_active":%s,"http_auth_user":"sphericon","http_auth_password":%q}`, id, url, active, secret)
	}
	const create, list = "POST /v1/webhooks", "GET /v1/webhooks"
	for name, test := range map[string]struct {
		hooks  []string
		active bool
		want   []string
	}{
		"created":                    {[]string{hook(1, "https://example.com/other", password, "1")}, true, []string{list, create}},
		"kept":                       {[]string{hook(1, "https://example.com/hook", password, "1")}, true, []string{list}},
		"replaced for a new secret":  {[]string{hook(1, "https://example.com/hook", "old", "1")}, true, []string{list, create, "DELETE /v1/webhooks/1"}},
		"replaced once switched off": {[]string{hook(1, "https://example.com/hook", password, "0")}, true, []string{list, create, "DELETE /v1/webhooks/1"}},
		"a second one removed":       {[]string{hook(1, "https://example.com/hook", password, "1"), hook(2, "https://example.com/hook", password, "1")}, true, []string{list, "DELETE /v1/webhooks/2"}},
		"removed":                    {[]string{hook(1, "https://example.com/hook", password, "1"), hook(2, "https://example.com/other", password, "1")}, false, []string{list, "DELETE /v1/webhooks/1"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *company {
				return &company{status: map[string]int{create: http.StatusCreated}, answers: map[string]string{
					list: `{"data":[` + strings.Join(test.hooks, ",") + `]}`, create: `{}`, "DELETE /v1/webhooks/1": `{}`, "DELETE /v1/webhooks/2": `{}`,
				}}
			}, func(t *testing.T, executor integrations.Executor, c *company) {
				if issue := subscribe(t, executor, test.active); issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || !slices.Equal(c.sent, test.want) {
					t.Errorf("issue %v after %v, want %v", issue, c.sent, test.want)
				}
				if slices.Contains(c.sent, create) && !strings.Contains(c.bodies[0], `"http_auth_password":"`+password+`"`) {
					t.Errorf("the webhook was created without its password")
				}
			})
		})
	}
}

func callback(secret, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook", Body: []byte(body),
		Settings: map[string]string{"webhookPassword": password},
		Headers: []*v1.CallbackHeader{
			{Name: "Content-Type", Values: [][]byte{[]byte("application/json")}},
			{Name: "Authorization", Values: [][]byte{[]byte("Basic " + base64.StdEncoding.EncodeToString([]byte("sphericon:"+secret)))}},
		},
	}
}

func deliver(t *testing.T, executor integrations.Executor, secret, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), callback(secret, body))
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// named is the one deal change a reply names, nil when it names none.
func named(reply *v1.VerifyCallbackResponse) *v1.NotificationReference {
	for _, reference := range reply.GetBusinessEvents().GetNotificationReferences() {
		return reference
	}
	return nil
}

func deal(action, status, person, previous string, attempt int) string {
	return fmt.Sprintf(`{"meta":{"action":%q,"entity":"deal","attempt":%d},"previous":%s,
		"data":{"id":12,"person_id":%s,"stage_id":5,"pipeline_id":2,"value":300,"currency":"EUR","status":%q,"title":"Secret plan","update_time":"2026-12-01T10:00:00Z"}}`,
		action, attempt, previous, person, status)
}

func TestWhichChangesOfADealAreReported(t *testing.T) {
	verified, unsupported := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	for name, test := range map[string]struct {
		secret, body string
		outcome      v1.CallbackOutcome
		kind         string
	}{
		"created":          {password, deal("create", "open", "7", "null", 1), verified, "created"},
		"stage":            {password, deal("change", "open", "7", `{"stage_id":4}`, 1), verified, "stage"},
		"won":              {password, deal("change", "won", "7", `{"status":"open","stage_id":4}`, 1), verified, "won"},
		"lost":             {password, deal("change", "lost", "7", `{"status":"open"}`, 1), verified, "lost"},
		"a lost reopened":  {password, deal("change", "open", "7", `{"status":"lost"}`, 1), unsupported, ""},
		"a won reopened":   {password, deal("change", "open", "7", `{"status":"won"}`, 1), verified, "reopened"},
		"won, then lost":   {password, deal("change", "lost", "7", `{"status":"won"}`, 1), verified, "lost"},
		"left by nobody":   {password, deal("change", "open", "null", `{"status":"won"}`, 1), verified, "reopened"},
		"another edit":     {password, deal("change", "open", "7", `{"title":"Old"}`, 1), unsupported, ""},
		"no person":        {password, deal("create", "open", "null", "null", 1), unsupported, ""},
		"deleted":          {password, `{"meta":{"action":"delete","entity":"deal"},"data":null,"previous":{"id":12}}`, unsupported, ""},
		"a wrong password": {"guess", deal("create", "open", "7", "null", 1), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, ""},
		"not JSON":         {password, `deal`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *company { return &company{} }, func(t *testing.T, executor integrations.Executor, _ *company) {
				reply := deliver(t, executor, test.secret, test.body)
				reference := named(reply)
				if reply.GetOutcome() != test.outcome || reference.GetKind() != test.kind {
					t.Fatalf("reply = %v", reply)
				}
				if test.kind == "" {
					return
				}
				if reference.GetId() != "12" || strings.Contains(string(reference.GetFacts()), "Secret plan") || reference.GetPerson() != nil {
					t.Fatalf("reference = %v", reference)
				}
				retry := deliver(t, executor, test.secret, strings.Replace(test.body, `"attempt":1`, `"attempt":2`, 1))
				if id := reference.GetDeliveryId(); id == "" || id != named(retry).GetDeliveryId() {
					t.Errorf("a retry of %q is another delivery", id)
				}
			})
		})
	}
}

func TestTwoMovesOfADealAreTwoDeliveries(t *testing.T) {
	each(t, func() *company { return &company{} }, func(t *testing.T, executor integrations.Executor, _ *company) {
		first := deal("change", "open", "7", `{"stage_id":4}`, 1)
		second := strings.Replace(first, "10:00:00Z", "10:00:05Z", 1)
		if a, b := deliver(t, executor, password, first), deliver(t, executor, password, second); named(a).GetDeliveryId() == named(b).GetDeliveryId() {
			t.Errorf("both moves are %q", named(a).GetDeliveryId())
		}
	})
}

func TestADealEventIsAboutItsPerson(t *testing.T) {
	const person = "GET /api/v2/persons/7"
	for name, test := range map[string]struct {
		person string
		status int
		check  func(t *testing.T, reply *v1.ResolveNotificationResponse, err error)
	}{
		"with an email": {`{"data":{"id":7,"first_name":"Ada","emails":[{"value":"ada@example.com","primary":true}]}}`, 200,
			func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
				items := reply.GetOperations().GetItems()
				if err != nil || len(items) != 2 {
					t.Fatalf("reply = %v, %v", reply, err)
				}
				var traits, properties map[string]any
				_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
				_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
				if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada]" || items[0].GetUserId() != "" || items[1].GetTrack().GetAction() != "Deal Won" ||
					fmt.Sprint(properties) != "map[currency:EUR dealId:12 pipeline:Sales stage:Contract value:300]" ||
					items[1].GetOccurredAt().AsTime().Format("2006-01-02T15:04:05Z07:00") != "2026-12-01T10:00:00Z" {
					t.Errorf("items = %v", items)
				}
			}},
		"without an email": {`{"data":{"id":7}}`, 200, func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			if err != nil || reply.GetOperations().GetItems()[0].GetIgnore() == nil {
				t.Errorf("reply = %v, %v", reply, err)
			}
		}},
		"deleted": {`{}`, 404, func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			if err != nil || reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
				t.Errorf("reply = %v, %v", reply, err)
			}
		}},
		"out of the user's sight": {`{}`, 403, func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			if err != nil || reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
				t.Errorf("reply = %v, %v", reply, err)
			}
		}},
		"while Pipedrive is down": {`{}`, 502, func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			if err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || reply.GetResult() != nil {
				t.Errorf("reply = %v, %v", reply, err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *company {
				return &company{status: map[string]int{person: test.status}, answers: map[string]string{
					person: test.person, "GET /api/v2/stages/5": `{"data":{"name":"Contract"}}`, "GET /api/v2/pipelines/2": `{"data":{"name":"Sales"}}`,
				}}
			}, func(t *testing.T, executor integrations.Executor, _ *company) {
				reference := deliver(t, executor, password, deal("change", "won", "7", `{"status":"open"}`, 1)).GetBusinessEvents().GetNotificationReferences()[0]
				reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
					Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)}, Reference: reference,
				})
				test.check(t, reply, err)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(pipedrive.New(&http.Client{Transport: &company{answers: map[string]string{"GET /v1/users/me": `{"data":{"id":1,"company_id":42}}`}}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, pipedrive.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != "42" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsPeopleIsNotTheEnd(t *testing.T) {
	for body, complete := range map[string]bool{
		`{"success":true,"data":[]}`: true, `{"success":true,"data":null}`: true, `{"success":true}`: false,
	} {
		each(t, func() *company {
			return &company{answers: map[string]string{"GET /api/v2/personFields": `{"data":[` + customFields + `]}`, "GET /api/v2/persons": body}}
		}, func(t *testing.T, executor integrations.Executor, _ *company) {
			if page := read(t, executor, "", nil); page.GetComplete() != complete || (page.GetIssue() == nil) != complete {
				t.Errorf("%s: page = %v", body, page)
			}
		})
	}
}

func TestARefusedCursorStartsTheListingOver(t *testing.T) {
	each(t, func() *company {
		return &company{
			answers: map[string]string{"GET /api/v2/personFields": `{"data":[` + customFields + `]}`, "GET /api/v2/persons": `{"data":[]}`},
			refused: "gone",
		}
	}, func(t *testing.T, executor integrations.Executor, c *company) {
		if page := read(t, executor, "gone", nil); !page.GetComplete() || page.GetIssue() != nil || len(c.sent) != 3 {
			t.Errorf("page = %v after %v", page, c.sent)
		}
		if query := c.queries["GET /api/v2/persons"]; strings.Contains(query, "cursor") {
			t.Errorf("query = %s", query)
		}
	})
	// A first page that is refused stays a refusal.
	each(t, func() *company {
		return &company{
			answers: map[string]string{"GET /api/v2/personFields": `{"data":[` + customFields + `]}`, "GET /api/v2/persons": `{"success":false}`},
			status:  map[string]int{"GET /api/v2/persons": http.StatusBadRequest},
		}
	}, func(t *testing.T, executor integrations.Executor, c *company) {
		if page := read(t, executor, "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || len(c.sent) != 2 {
			t.Errorf("page = %v after %v", page, c.sent)
		}
	})
}

func TestWonDeals(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		status := func(won bool) string {
			if won {
				return "won"
			}
			return "open"
		}
		last, before := history.Moves[len(history.Moves)-1], false
		if len(history.Moves) > 1 {
			before = history.Moves[len(history.Moves)-2].Won
		}
		person, value, currency := "7", cmp.Or(history.Amount, "0"), "null"
		if history.Nobody {
			person = "null"
		}
		if history.Currency != "" {
			currency = strconv.Quote(history.Currency)
		}
		previous := `{"stage_id":4}`
		if last.Won != before {
			previous = fmt.Sprintf(`{"status":%q}`, status(before))
		}
		updated, pipeline := last.At, 2
		if last.Elsewhere {
			previous, pipeline = `{"stage_id":4,"pipeline_id":2}`, 3
		}
		if history.Edited {
			previous, updated = `{"value":1200}`, updated.Add(time.Hour)
		}
		// The webhook says all of the deal that the adapter takes, so the moves made later show nowhere.
		body := fmt.Sprintf(`{"meta":{"action":"change","entity":"deal"},"previous":%s,"data":{"id":12,"person_id":%s,"stage_id":5,"pipeline_id":%d,
			"value":%s,"currency":%s,"status":%q,"update_time":%q}}`, previous, person, pipeline, value, currency, status(last.Won), updated.Format(time.RFC3339))
		return integrationstest.DealReport{
			Provider: pipedrive.New(&http.Client{Transport: &company{answers: map[string]string{
				"GET /api/v2/persons/7": `{"data":{"id":7,"emails":[{"value":"ada@example.com","primary":true}]}}`,
				"GET /api/v2/stages/5":  `{"data":{"name":"Contract"}}`, "GET /api/v2/pipelines/2": `{"data":{"name":"Sales"}}`,
			}}}),
			Callback: callback(password, body),
			Resolve: &v1.ResolveNotificationRequest{
				Account: &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)},
			},
		}
	})
}

func TestADealAddedAsWonIsWon(t *testing.T) {
	each(t, func() *company {
		return &company{answers: map[string]string{
			"GET /api/v2/persons/7": `{"data":{"id":7,"emails":[{"value":"ada@example.com","primary":true}]}}`,
			"GET /api/v2/stages/5":  `{"data":{"name":"Contract"}}`, "GET /api/v2/pipelines/2": `{"data":{"name":"Sales"}}`,
		}}
	}, func(t *testing.T, executor integrations.Executor, _ *company) {
		reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account:   &v1.Account{ProviderId: pipedrive.ID, SettingsVersion: pipedrive.SettingsVersion, Id: "42", Access: integrations.ByCredentials(token)},
			Reference: named(deliver(t, executor, password, deal("create", "won", "7", "null", 1))),
		})
		if err != nil {
			t.Fatal(err)
		}
		if track := reply.GetOperations().GetItems()[1].GetTrack(); track.GetAction() != "Deal Created" || track.GetDealWon().GetAmount() != "300" {
			t.Errorf("track = %v", track)
		}
	})
}
