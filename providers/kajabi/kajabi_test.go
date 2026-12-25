package kajabi_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/kajabi"
)

var (
	//go:embed testdata/contacts.json
	sampleContacts string
	//go:embed testdata/customer.json
	sampleCustomer string
	//go:embed testdata/purchase.json
	samplePurchase string
	//go:embed testdata/transaction.json
	sampleTransaction string
	//go:embed testdata/progress.json
	sampleProgress string
	//go:embed testdata/webhook_course.json
	sampleWebhook string
)

const address = "https://example.com/hook?source=a"

var credentials = map[string]string{"clientId": "example-id", "clientSecret": "example-secret"}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers "METHOD /path" and keeps what it was asked.
type api struct {
	replies map[string]reply
	calls   []string
	queries []string
	bodies  []string
}

func account() map[string]reply {
	return map[string]reply{
		"POST /v1/oauth/token": {body: `{"access_token":"example-bearer"}`},
		"GET /v1/sites":        {body: `{"data":[{"id":"2","type":"sites"}],"links":{}}`},
		"GET /v1/sites/2":      {body: `{"data":{"id":"2","type":"sites"}}`},
		"GET /v1/contacts":     {body: `{"data":[],"links":{}}`},
		"GET /v1/hooks":        {body: `{"data":[],"links":{}}`},
		"GET /v1/customers/70": {body: sampleCustomer},
		"GET /v1/offers/90":    {body: `{"data":{"id":"90","type":"offers","attributes":{"title":"Cake Pops 101"}}}`},
		"GET /v1/courses/55":   {body: `{"data":{"id":"55","type":"courses","attributes":{"title":"Baking"}}}`},
	}
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
	}
	authorized := req.Header.Get("Authorization") == "Bearer example-bearer"
	if req.URL.Path == "/v1/oauth/token" {
		form, _ := url.ParseQuery(body)
		authorized = req.Header.Get("Authorization") == "" && form.Get("client_id") == "example-id" &&
			form.Get("client_secret") == "example-secret" && form.Get("grant_type") == "client_credentials"
	}
	if req.URL.Scheme != "https" || req.URL.Host != "api.kajabi.com" || !authorized {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + req.URL.Path
	s.calls = append(s.calls, call)
	s.queries = append(s.queries, req.URL.RawQuery)
	if req.Method == http.MethodPost && req.URL.Path != "/v1/oauth/token" {
		s.bodies = append(s.bodies, body)
	}
	r, ok := s.replies[call]
	if !ok {
		r = reply{status: http.StatusNotFound}
	}
	if r.failure != nil {
		return nil, r.failure
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, change func(map[string]reply), run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{replies: account()}
			if change != nil {
				change(s.replies)
			}
			registry := integrations.NewRegistry()
			if err := registry.Register(kajabi.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor, account string, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: kajabi.ID, SettingsVersion: 1, AccountId: account, Credentials: values,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: kajabi.ID, SettingsVersion: 1, AccountId: "2", StreamId: "contacts", SyncMode: "all",
		Credentials: credentials, Checkpoint: []byte(checkpoint),
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func with(key, value string) map[string]string {
	return map[string]string{"clientId": "example-id", "clientSecret": "example-secret", key: value}
}

func TestTheSiteIsTheAccount(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, "", credentials)
		if report.GetAccountId() != "2" || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("report = %v", report)
		}
		if report := check(t, executor, "", with("siteId", "9")); report.GetIssue() != v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED {
			t.Errorf("unknown site = %v", report)
		}
		if report := check(t, executor, "9", credentials); report.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
			t.Errorf("another account = %v", report)
		}
	})
	two := func(replies map[string]reply) {
		replies["GET /v1/sites"] = reply{body: `{"data":[{"id":"2"},{"id":"3"}],"links":{}}`}
	}
	each(t, two, func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, "", credentials); report.GetIssue() != v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED {
			t.Errorf("unchosen site = %v", report)
		}
		if report := check(t, executor, "", with("siteId", "3")); report.GetAccountId() != "3" {
			t.Errorf("chosen site = %v", report)
		}
		if report := check(t, executor, "2", with("siteId", "3")); report.GetAccountId() != "2" {
			t.Errorf("bound site = %v", report)
		}
	})
}

func TestAKeyThatCannotMakeWebhooks(t *testing.T) {
	forbidden := func(replies map[string]reply) { replies["GET /v1/hooks"] = reply{status: http.StatusForbidden} }
	each(t, forbidden, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, "", credentials)
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE ||
			report.GetSubscriptionTopics()[0].GetIssue() != v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
			t.Errorf("report = %v", report)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, want := range map[string]struct {
		reply reply
		issue v1.CheckIssue
	}{
		"unauthorized": {reply{status: 401}, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS},
		"forbidden":    {reply{status: 403}, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		"not found":    {reply{status: 404}, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED},
		"throttled":    {reply{status: 429}, v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"down":         {reply{status: 503}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"redirect":     {reply{status: 302}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"not JSON":     {reply{body: `<html>`}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"unreachable":  {reply{failure: errors.New("example-secret leaked")}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(replies map[string]reply) { replies["GET /v1/sites"] = want.reply },
				func(t *testing.T, executor integrations.Executor, s *api) {
					report := check(t, executor, "", credentials)
					if report.GetIssue() != want.issue || strings.Contains(report.String(), "example-") {
						t.Errorf("report = %v after %v", report, s.calls)
					}
					if len(s.calls) != 2 {
						t.Errorf("calls = %v", s.calls)
					}
				})
		})
	}
	refused := func(replies map[string]reply) { replies["POST /v1/oauth/token"] = reply{status: http.StatusBadRequest} }
	each(t, refused, func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, "", credentials); report.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
			t.Errorf("refused grant = %v", report)
		}
	})
}

func TestContacts(t *testing.T) {
	each(t, func(replies map[string]reply) { replies["GET /v1/contacts"] = reply{body: sampleContacts} },
		func(t *testing.T, executor integrations.Executor, s *api) {
			page := read(t, executor, "")
			if page.GetComplete() || string(page.GetCheckpoint()) != "2" || len(page.GetOperations()) != 3 {
				t.Fatalf("page = %v", page)
			}
			first, second := page.GetOperations()[0].GetCustomer(), page.GetOperations()[1].GetCustomer()
			if first.GetFirstName() != "Jane" || first.GetLastName() != "Van Doe" || first.GetPhone() != "+15550109999" ||
				first.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED {
				t.Errorf("customer = %v", first)
			}
			if second.GetEmailSubscription() != nil {
				t.Errorf("a false flag is no answer: %v", second)
			}
			if page.GetOperations()[2].GetSkipped().GetExternalId() != "13" {
				t.Errorf("skipped = %v", page.GetOperations()[2])
			}
			query, _ := url.ParseQuery(s.queries[len(s.queries)-1])
			if query.Get("filter[site_id]") != "2" || query.Get("sort") != "created_at" || query.Get("page[number]") != "1" {
				t.Errorf("query = %v", query)
			}
		})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		if page := read(t, executor, "2"); !page.GetComplete() || page.GetIssue() != 0 {
			t.Errorf("last page = %v", page)
		}
	})
	gone := func(replies map[string]reply) { delete(replies, "GET /v1/sites/2") }
	each(t, gone, func(t *testing.T, executor integrations.Executor, _ *api) {
		if page := read(t, executor, ""); page.GetIssue() != v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
			t.Errorf("another account = %v", page)
		}
	})
}

func verify(t *testing.T, executor integrations.Executor, url, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		ProviderId: kajabi.ID, SettingsVersion: 1, Method: http.MethodPost, Url: url, Body: []byte(body),
		Settings: map[string]string{"webhookToken": "tok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestACallbackNamesTheRecordAlone(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		for body, want := range map[string]string{
			sampleWebhook: "course_completed 55:70",
			strings.Replace(sampleWebhook, `"event": "course_completed"`, `"event": "course_started"`, 1): "course_started 55:70",
			`{"id":"d","event":"purchase","payload":[{"id":"501","type":"purchases"}]}`:                   "purchase 501",
			`{"id":"d","event":"payment_succeeded","payload":[{"id":"800","type":"transactions"}]}`:       "payment_succeeded 800",
		} {
			first := verify(t, executor, address+"&token=tok", body).GetBusinessEvents().GetNotificationReferences()
			again := verify(t, executor, address+"&token=tok", strings.Replace(body, `"id"`, `"id2"`, 0)).
				GetBusinessEvents().GetNotificationReferences()
			if len(first) != 1 || first[0].GetKind()+" "+first[0].GetId() != want || len(first[0].GetFacts()) != 0 ||
				first[0].GetDeliveryId() != again[0].GetDeliveryId() {
				t.Errorf("%s: references = %v", want, first)
			}
		}
		for _, forged := range []string{address, address + "&token=other", "https://example.com/hook"} {
			if got := verify(t, executor, forged, sampleWebhook).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Errorf("%s = %v", forged, got)
			}
		}
		for body, want := range map[string]v1.CallbackOutcome{
			`{"event":"tag_added","payload":[]}`:                                v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
			`{"event":"purchase","payload":[{"id":"../1","type":"purchases"}]}`: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
			`no`: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
		} {
			if got := verify(t, executor, address+"&token=tok", body).GetOutcome(); got != want {
				t.Errorf("%s = %v", body, got)
			}
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, kind, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.(integrations.NotificationResolver).ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		ProviderId: kajabi.ID, SettingsVersion: 1, AccountId: "2", Credentials: credentials,
		Reference: &v1.NotificationReference{Kind: kind, Id: id, DeliveryId: kind + ":" + id},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// tracked is the person, the fact and its time and properties.
func tracked(t *testing.T, response *v1.ResolveNotificationResponse) (email, action, id, at string, properties map[string]any) {
	t.Helper()
	items := response.GetOperations().GetItems()
	if len(items) != 2 {
		t.Fatalf("response = %v", response)
	}
	var traits struct{ Email string }
	if err := json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits); err != nil || items[1].GetUserId() != "" {
		t.Fatal(response)
	}
	if err := json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties); err != nil {
		t.Fatal(err)
	}
	return traits.Email, items[1].GetTrack().GetAction(), items[1].GetMessageId(),
		items[1].GetOccurredAt().AsTime().Format("2006-01-02T15:04:05Z"), properties
}

func reason(response *v1.ResolveNotificationResponse) string {
	items := response.GetOperations().GetItems()
	if len(items) != 1 {
		return ""
	}
	return items[0].GetIgnore().GetReason()
}

func TestAPurchase(t *testing.T) {
	for name, test := range map[string]struct {
		change [2]string
		action string
		ignore string
	}{
		"one-off":      {action: "Offer Purchased"},
		"subscription": {change: [2]string{`"single"`, `"subscription"`}, action: "Subscription Started"},
		"payment plan": {change: [2]string{`"multipay_payments_made": null`, `"multipay_payments_made": 1, "payment_plan_total_payments": 3`}, action: "Subscription Started"},
		"plan change":  {change: [2]string{`"single"`, `"subscription", "replaced_purchase_id": "400"`}, action: "Subscription Changed"},
		"deactivated":  {change: [2]string{`"deactivated_at": null`, `"deactivated_at": "2025-08-01T00:00:00Z"`}, ignore: "the purchase is no longer active"},
		"failed":       {change: [2]string{`"currency"`, `"status": "failed", "currency"`}, ignore: "the purchase was not completed"},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(samplePurchase, test.change[0], test.change[1], 1)
			each(t, func(replies map[string]reply) { replies["GET /v1/purchases/501"] = reply{body: body} },
				func(t *testing.T, executor integrations.Executor, _ *api) {
					response := resolve(t, executor, "purchase", "501")
					if test.ignore != "" {
						if reason(response) != test.ignore {
							t.Errorf("response = %v", response)
						}
						return
					}
					email, action, id, at, properties := tracked(t, response)
					if email != "jane@example.com" || action != test.action || id != "purchase:501" || at != "2025-07-31T16:59:27Z" ||
						properties["offerName"] != "Cake Pops 101" || properties["unitAmount"] != 199.0 {
						t.Errorf("%s %s %s %s %v", email, action, id, at, properties)
					}
				})
		})
	}
}

func TestAPayment(t *testing.T) {
	each(t, func(replies map[string]reply) { replies["GET /v1/transactions/800"] = reply{body: sampleTransaction} },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			_, action, id, at, properties := tracked(t, resolve(t, executor, "payment_succeeded", "800"))
			if action != "Invoice Paid" || id != "paid:800" || at != "2025-07-31T17:10:19Z" || properties["total"] != 10.0 ||
				properties["subscriptionId"] != "501" || properties["offerName"] != "Cake Pops 101" {
				t.Errorf("%s %s %s %v", action, id, at, properties)
			}
		})
	for _, change := range [][2]string{{`"succeeded"`, `"failed"`}, {`"subscription_charge"`, `"refund"`}, {`1000`, `0`}} {
		body := strings.Replace(sampleTransaction, change[0], change[1], 1)
		each(t, func(replies map[string]reply) { replies["GET /v1/transactions/800"] = reply{body: body} },
			func(t *testing.T, executor integrations.Executor, _ *api) {
				if got := reason(resolve(t, executor, "payment_succeeded", "800")); got != "the transaction is not money received" {
					t.Errorf("%v: %q", change, got)
				}
			})
	}
	yen := strings.Replace(sampleTransaction, `"USD"`, `"JPY"`, 1)
	each(t, func(replies map[string]reply) { replies["GET /v1/transactions/800"] = reply{body: yen} },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			_, _, _, _, properties := tracked(t, resolve(t, executor, "payment_succeeded", "800"))
			if _, stated := properties["total"]; stated {
				t.Errorf("properties = %v", properties)
			}
		})
}

func TestCourseProgress(t *testing.T) {
	progress := func(body string) func(map[string]reply) {
		return func(replies map[string]reply) { replies["GET /v1/course_progress"] = reply{body: body} }
	}
	each(t, progress(sampleProgress), func(t *testing.T, executor integrations.Executor, s *api) {
		email, action, id, at, properties := tracked(t, resolve(t, executor, "course_completed", "55:70"))
		if email != "jane@example.com" || action != "Course Completed" || id != "course_completed:55:70" ||
			at != "2025-08-02T09:00:00Z" || properties["courseName"] != "Baking" {
			t.Errorf("%s %s %s %s %v", email, action, id, at, properties)
		}
		_, action, _, at, _ = tracked(t, resolve(t, executor, "course_started", "55:70"))
		if action != "Course Started" || at != "2025-08-01T09:00:00Z" {
			t.Errorf("%s at %s", action, at)
		}
		if !slices.ContainsFunc(s.queries, func(raw string) bool {
			query, _ := url.ParseQuery(raw)
			return query.Get("filter[product_id]") == "55" && query.Get("filter[customer_id]") == "70"
		}) {
			t.Errorf("queries = %v", s.queries)
		}
	})
	each(t, progress(strings.Replace(sampleProgress, `"completed": true`, `"completed": false`, 1)),
		func(t *testing.T, executor integrations.Executor, _ *api) {
			if got := reason(resolve(t, executor, "course_completed", "55:70")); got != "the course is not completed" {
				t.Errorf("reason = %q", got)
			}
		})
	each(t, progress(`{"data":[],"links":{}}`), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, "course_completed", "55:70"); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("response = %v", got)
		}
	})
}

func TestWhatIsNotReported(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, "purchase", "501"); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("missing = %v", got)
		}
	})
	for body, want := range map[string]string{
		strings.Replace(sampleCustomer, `"id": "2"`, `"id": "3"`, 1):   "the customer belongs to another site",
		strings.Replace(sampleCustomer, `"jane@example.com"`, `""`, 1): "the customer has no email address",
	} {
		each(t, func(replies map[string]reply) {
			replies["GET /v1/purchases/501"] = reply{body: samplePurchase}
			replies["GET /v1/customers/70"] = reply{body: body}
		}, func(t *testing.T, executor integrations.Executor, _ *api) {
			if got := reason(resolve(t, executor, "purchase", "501")); got != want {
				t.Errorf("reason = %q, want %q", got, want)
			}
		})
	}
	each(t, func(replies map[string]reply) { replies["GET /v1/purchases/501"] = reply{status: 429} },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			if got := resolve(t, executor, "purchase", "501"); got.GetIssue() != v1.CheckIssue_CHECK_ISSUE_THROTTLED {
				t.Errorf("throttled = %v", got)
			}
		})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, saved map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: kajabi.ID, SettingsVersion: 1, AccountId: "2", TopicId: "activity", Url: address, Active: active,
		Credentials: credentials, VerificationSettings: saved,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func hooks(rows ...[3]string) string {
	var out []string
	for _, row := range rows {
		out = append(out, `{"id":"`+row[0]+`","type":"hooks","attributes":{"event":"`+row[1]+`","target_url":"`+row[2]+`"},"relationships":{"site":{"data":{"id":"2"}}}}`)
	}
	return `{"data":[` + strings.Join(out, ",") + `],"links":{}}`
}

func TestSubscriptionMakesAWebhookOfEachEvent(t *testing.T) {
	created := func(replies map[string]reply) { replies["POST /v1/hooks"] = reply{status: http.StatusCreated} }
	each(t, created, func(t *testing.T, executor integrations.Executor, s *api) {
		response := subscribe(t, executor, true, nil)
		token := response.GetVerificationSettings()["webhookToken"]
		if response.GetIssue() != 0 || token == "" || len(s.bodies) != 4 {
			t.Fatalf("response = %v, %v", response, s.calls)
		}
		var sent struct {
			Data struct {
				Attributes map[string]string
			}
		}
		if err := json.Unmarshal([]byte(s.bodies[0]), &sent); err != nil {
			t.Fatal(err)
		}
		target, _ := url.Parse(sent.Data.Attributes["target_url"])
		if target.Query().Get("token") != token || target.Query().Get("source") != "a" {
			t.Errorf("target = %v", target)
		}
		if verify(t, executor, address+"&token=tok", sampleWebhook).GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
			t.Error("callback not verified")
		}
	})
	present := func(replies map[string]reply) {
		created(replies)
		replies["GET /v1/hooks"] = reply{body: hooks(
			[3]string{"1", "purchase", address + "&token=kept"},
			[3]string{"2", "purchase", address + "&token=kept"},
			[3]string{"3", "payment_succeeded", address + "&token=old"},
			[3]string{"4", "tag_added", address + "&token=kept"},
			[3]string{"5", "purchase", "https://example.com/another"},
		)}
		for _, id := range []string{"2", "3", "4", "1"} {
			replies["DELETE /v1/hooks/"+id] = reply{status: http.StatusNoContent}
		}
	}
	each(t, present, func(t *testing.T, executor integrations.Executor, s *api) {
		response := subscribe(t, executor, true, map[string]string{"webhookToken": "kept"})
		var deleted []string
		for _, call := range s.calls {
			if id, ok := strings.CutPrefix(call, "DELETE /v1/hooks/"); ok {
				deleted = append(deleted, id)
			}
		}
		if response.GetIssue() != 0 || response.GetVerificationSettings()["webhookToken"] != "kept" ||
			!slices.Equal(deleted, []string{"2", "3", "4"}) || len(s.bodies) != 3 {
			t.Errorf("deleted %v, made %d, %v", deleted, len(s.bodies), response)
		}
	})
	each(t, present, func(t *testing.T, executor integrations.Executor, s *api) {
		if response := subscribe(t, executor, false, nil); response.GetIssue() != 0 || len(s.bodies) != 0 ||
			slices.Contains(s.calls, "DELETE /v1/hooks/5") || !slices.Contains(s.calls, "DELETE /v1/hooks/1") {
			t.Errorf("removal = %v, %v", response, s.calls)
		}
	})
	refused := func(replies map[string]reply) { replies["POST /v1/hooks"] = reply{status: http.StatusForbidden} }
	each(t, refused, func(t *testing.T, executor integrations.Executor, _ *api) {
		response := subscribe(t, executor, true, nil)
		if response.GetIssue() != v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED || response.GetVerificationSettings()["webhookToken"] == "" {
			t.Errorf("response = %v", response)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	s := &api{replies: account()}
	if err := registry.Register(kajabi.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, kajabi.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: kajabi.ID, SettingsVersion: version, Credentials: example.Account,
			})
			if err != nil || report.GetAccountId() != "2" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
