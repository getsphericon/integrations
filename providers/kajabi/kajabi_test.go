package kajabi_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/kajabi"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

const (
	address = "https://example.com/hook?source=a"
	secret  = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	// hooked is the address with the secret, as Kajabi is given it.
	hooked = "https://example.com/hook?source=a&token=ABCDEFGHIJKLMNOPQRSTUVWX23"
)

var credentials = map[string]string{"clientId": "example-id", "clientSecret": "example-secret"}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status  int
	body    string
	failure error
}

// api answers "METHOD /path" and keeps what it was asked. A list of the contacts is named by its opt-out filter too.
type api struct {
	replies map[string]reply
	calls   []string
	queries map[string]url.Values
	bodies  []string
}

func account() map[string]reply {
	return map[string]reply{
		"POST /v1/oauth/token": {body: `{"access_token":"example-bearer"}`},
		"GET /v1/sites":        {body: `{"data":[{"id":"2","type":"sites"}],"links":{}}`},
		"GET /v1/sites/2":      {body: `{"data":{"id":"2","type":"sites"}}`},
		"GET /v1/contacts":     {body: `{"data":[],"links":{}}`},
		"GET /v1/hooks":        {body: `{"data":[],"links":{}}`},

		"GET /v1/contacts opted_out":             {body: `{"data":[],"links":{}}`},
		"GET /v1/contacts manually_unsubscribed": {body: `{"data":[],"links":{}}`},
		"GET /v1/customers/70":                   {body: sampleCustomer},
		"GET /v1/offers/90":                      {body: `{"data":{"id":"90","type":"offers","attributes":{"title":"Cake Pops 101"}}}`},
		"GET /v1/courses/55":                     {body: `{"data":{"id":"55","type":"courses","attributes":{"title":"Baking"}}}`},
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
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + req.URL.Path
	for _, filter := range []string{"opted_out", "manually_unsubscribed"} {
		if req.URL.Query().Has("filter[" + filter + "_in_last]") {
			call += " " + filter
		}
	}
	s.calls = append(s.calls, call)
	s.queries[call] = req.URL.Query()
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
			s := &api{replies: account(), queries: map[string]url.Values{}}
			if change != nil {
				change(s.replies)
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(kajabi.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func answering(call string, r reply) func(map[string]reply) {
	return func(replies map[string]reply) { replies[call] = r }
}

func without(call string) func(map[string]reply) {
	return func(replies map[string]reply) { delete(replies, call) }
}

// listing is the last page of a list.
func listing(rows ...any) string {
	return jsontest.Of(object{"data": append(list{}, rows...), "links": object{}})
}

func check(t *testing.T, executor integrations.Executor, account string, values map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(values)},
	})
	require.NoError(t, err)
	return report
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1, Id: "2", Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
		Checkpoint: []byte(checkpoint),
	})
	require.NoError(t, err)
	return page
}

func TestTheSiteIsTheAccount(t *testing.T) {
	one, two := listing(object{"id": "2", "type": "sites"}), listing(object{"id": "2"}, object{"id": "3"})
	for name, test := range map[string]struct {
		sites, account, chosen string
		want                   string
		issue                  v1.IssueKind
	}{
		"the only site":   {sites: one, want: "2"},
		"an unknown site": {sites: one, chosen: "9", issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"another account": {sites: one, account: "9", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no site chosen":  {sites: two, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a chosen site":   {sites: two, chosen: "3", want: "3"},
		"a bound site":    {sites: two, account: "2", chosen: "3", want: "2"},
	} {
		t.Run(name, func(t *testing.T) {
			values := maps.Clone(credentials)
			if test.chosen != "" {
				values["siteId"] = test.chosen
			}
			each(t, answering("GET /v1/sites", reply{body: test.sites}), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, test.account, values)
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.Equal(t, test.want, report.GetAccountId())
				if test.want == "" {
					assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
					assert.Equal(t, []string{"POST /v1/oauth/token", "GET /v1/sites"}, s.calls)
					return
				}
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Equal(t, test.want, s.queries["GET /v1/contacts"].Get("filter[site_id]"))
			})
		})
	}
}

func TestAKeyThatCannotMakeWebhooks(t *testing.T) {
	each(t, answering("GET /v1/hooks", reply{status: http.StatusForbidden}), func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, "", credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		require.Len(t, report.GetSubscriptionTopics(), 1)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, report.GetSubscriptionTopics()[0].GetIssue().GetKind())
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	grant, sites := []string{"POST /v1/oauth/token"}, []string{"POST /v1/oauth/token", "GET /v1/sites"}
	for name, test := range map[string]struct {
		reply reply
		issue v1.IssueKind
		// calls are those made, the last of which has the reply.
		calls []string
	}{
		"forbidden":     {reply{status: http.StatusForbidden}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, sites},
		"not found":     {reply{status: http.StatusNotFound}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, sites},
		"unreachable":   {reply{failure: errors.New("example-secret leaked")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, sites},
		"refused grant": {reply{status: http.StatusBadRequest}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, grant},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(test.calls[len(test.calls)-1], test.reply), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, "", credentials)
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.NotContains(t, report.String(), "example-")
				assert.Equal(t, test.calls, s.calls)
			})
		})
	}
}

func subscription(state v1.EmailSubscriptionState) *v1.EmailSubscription {
	return &v1.EmailSubscription{State: state}
}

func imported(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

func TestContacts(t *testing.T) {
	t.Run("a page", func(t *testing.T) {
		each(t, answering("GET /v1/contacts", reply{body: sampleContacts}), func(t *testing.T, executor integrations.Executor, s *api) {
			// A false flag is no answer, and the contact of another site is not the account's.
			want := &v1.ReadImportPageResponse{Checkpoint: []byte("2:1:1"), Operations: []*v1.ImportOperation{
				imported(&v1.Customer{
					ExternalId: "11", Email: "jane@example.com", FirstName: "Jane", LastName: "Van Doe", Phone: "+14155550199",
					EmailSubscription: subscription(v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED),
				}),
				imported(&v1.Customer{ExternalId: "12", Email: "john@example.com", FirstName: "John"}),
				{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
					ExternalId: "13", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
				}}},
			}}
			assert.Empty(t, cmp.Diff(want, read(t, executor, ""), protocmp.Transform()))
			assert.Equal(t, url.Values{
				"filter[site_id]": {"2"}, "sort": {"created_at"}, "page[number]": {"1"}, "page[size]": {"100"},
			}, s.queries["GET /v1/contacts"])
		})
	})
	t.Run("the last page", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
			page := read(t, executor, "2:1:1")
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
			assert.Empty(t, page.GetCheckpoint())
			assert.Equal(t, "2", s.queries["GET /v1/contacts"].Get("page[number]"))
		})
	})
	t.Run("another account", func(t *testing.T) {
		each(t, without("GET /v1/sites/2"), func(t *testing.T, executor integrations.Executor, s *api) {
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, read(t, executor, "").GetIssue().GetKind())
			assert.Equal(t, []string{"POST /v1/oauth/token", "GET /v1/sites/2"}, s.calls)
		})
	})
}

func TestAnOptOutIsToldFromNoAnswer(t *testing.T) {
	row := func(id, at string, subscribed bool) object {
		return object{"id": id, "attributes": object{"email": "p" + id + "@example.com", "subscribed": subscribed, "created_at": at}}
	}
	page := func(next string, rows ...any) reply {
		return reply{body: jsontest.Of(object{"data": rows, "links": object{"next": next}})}
	}
	first, second := row("1", "2025-01-01T00:00:00Z", false), row("2", "2025-01-02T00:00:00Z", false)
	third, fourth := row("3", "2025-01-03T00:00:00Z", true), row("4", "2025-01-04T00:00:00Z", false)
	each(t, func(replies map[string]reply) {
		replies["GET /v1/contacts"] = page("more", first, second, third, fourth)
		// Contact 3 has come back, and the list goes on past the page of all contacts.
		replies["GET /v1/contacts opted_out"] = page("more", second, third, row("9", "2025-02-01T00:00:00Z", false))
		replies["GET /v1/contacts manually_unsubscribed"] = page("", fourth)
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		no := subscription(v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED)
		yes := subscription(v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED)
		want := &v1.ReadImportPageResponse{Checkpoint: []byte("2:1:1"), Operations: []*v1.ImportOperation{
			imported(&v1.Customer{ExternalId: "1", Email: "p1@example.com"}),
			imported(&v1.Customer{ExternalId: "2", Email: "p2@example.com", EmailSubscription: no}),
			imported(&v1.Customer{ExternalId: "3", Email: "p3@example.com", EmailSubscription: yes}),
			imported(&v1.Customer{ExternalId: "4", Email: "p4@example.com", EmailSubscription: no}),
		}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, ""), protocmp.Transform()))
		for _, filter := range []string{"opted_out", "manually_unsubscribed"} {
			query := s.queries["GET /v1/contacts "+filter]
			assert.Equal(t, "36500", query.Get("filter["+filter+"_in_last]"))
			assert.Equal(t, "2", query.Get("filter[site_id]"))
		}
	})
}

// verify delivers body to the address url of a source whose secret is the one of hooked.
func verify(t *testing.T, executor integrations.Executor, url, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: url, Body: []byte(body),
		Settings: map[string]string{"webhookToken": secret},
	})
	require.NoError(t, err)
	return response
}

func TestACallbackNamesTheRecordAlone(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.NotificationReference
	}{
		"a completed course": {sampleWebhook, &v1.NotificationReference{
			Kind: "course_completed", Id: "55:70", DeliveryId: "course_completed:55:70:946684800",
		}},
		"a later completion": {
			jsontest.Edit(t, sampleWebhook, jsontest.Replace("/payload/0/meta/completed_at", "2000-01-02T00:00:00Z")),
			&v1.NotificationReference{Kind: "course_completed", Id: "55:70", DeliveryId: "course_completed:55:70:946771200"},
		},
		"a started course": {
			jsontest.Edit(t, sampleWebhook, jsontest.Replace("/event", "course_started"),
				jsontest.Replace("/payload/0/meta", object{"started_at": "2000-01-03T00:00:00Z"})),
			&v1.NotificationReference{Kind: "course_started", Id: "55:70", DeliveryId: "course_started:55:70:946857600"},
		},
		"a course without a time": {
			jsontest.Edit(t, sampleWebhook, jsontest.Replace("/event", "course_started")),
			&v1.NotificationReference{Kind: "course_started", Id: "55:70", DeliveryId: "course_started:55:70"},
		},
		"a purchase": {
			`{"id":"d","event":"purchase","payload":[{"id":"501","type":"purchases"}]}`,
			&v1.NotificationReference{Kind: "purchase", Id: "501", DeliveryId: "purchase:501"},
		},
		"a payment": {
			`{"id":"d","event":"payment_succeeded","payload":[{"id":"800","type":"transactions"}]}`,
			&v1.NotificationReference{Kind: "payment_succeeded", Id: "800", DeliveryId: "payment_succeeded:800"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			// One occurrence may come twice under two delivery ids.
			again := jsontest.Edit(t, test.body, jsontest.Replace("/id", "another"))
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
				for _, body := range []string{test.body, again} {
					response := verify(t, executor, hooked, body)
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
					want := &v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{test.want}}
					assert.Empty(t, cmp.Diff(want, response.GetBusinessEvents(), protocmp.Transform()))
				}
			})
		})
	}
}

func TestCallbacksThatAreNotTaken(t *testing.T) {
	for name, test := range map[string]struct {
		url, body string
		want      v1.CallbackOutcome
	}{
		"no token":      {address, sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another token": {"https://example.com/hook?source=a&token=other", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no query":      {"https://example.com/hook", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another event": {hooked, `{"event":"tag_added","payload":[]}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"not an id":     {hooked, `{"event":"purchase","payload":[{"id":"../1","type":"purchases"}]}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"not JSON":      {hooked, `no`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
				response := verify(t, executor, test.url, test.body)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1}, Method: http.MethodPost,
			Url: "https://example.com/hook", Body: []byte(sampleWebhook),
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
		assert.Nil(t, response.GetBusinessEvents())
	})
}

func resolve(t *testing.T, executor integrations.Executor, kind, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1, Id: "2", Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: kind, Id: id, DeliveryId: kind + ":" + id},
	})
	require.NoError(t, err)
	return response
}

// jane is the sample customer.
var jane = object{"email": "jane@example.com", "name": "Jane Doe"}

// fact is what a resolution records, and of whom.
type fact struct {
	action, id, at     string
	person, properties object
}

func assertFact(t *testing.T, want fact, response *v1.ResolveNotificationResponse) {
	t.Helper()
	items := response.GetOperations().GetItems()
	require.Len(t, items, 2, "%v", response)
	for _, item := range items {
		assert.Equal(t, want.id, item.GetMessageId())
		assert.Equal(t, want.at, item.GetOccurredAt().AsTime().Format(time.RFC3339Nano))
		assert.Empty(t, item.GetUserId())
	}
	jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), jsontest.Of(want.person))
	assert.Equal(t, want.action, items[1].GetTrack().GetAction())
	jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(want.properties))
}

func assertIgnored(t *testing.T, reason string, response *v1.ResolveNotificationResponse) {
	t.Helper()
	items := response.GetOperations().GetItems()
	require.Len(t, items, 1, "%v", response)
	assert.Equal(t, reason, items[0].GetIgnore().GetReason())
}

// set gives an attribute that the sample record has another value.
func set(name string, value any) jsontest.Change {
	return jsontest.Replace("/data/attributes/"+name, value)
}

// add gives the sample record an attribute it lacks.
func add(name string, value any) jsontest.Change {
	return jsontest.Add("/data/attributes/"+name, value)
}

// bought are the properties of the sample purchase, and more.
func bought(more object) object {
	properties := object{
		"purchaseId": "501", "currency": "USD", "unitAmount": json.Number("199.00"), "quantity": 1, "offerId": "90", "offerName": "Cake Pops 101",
	}
	maps.Copy(properties, more)
	return properties
}

func TestAPurchase(t *testing.T) {
	subscribed := object{"subscriptionId": "501", "status": "active"}
	for name, test := range map[string]struct {
		changes []jsontest.Change
		action  string
		more    object
		ignore  string
	}{
		"one-off":      {action: "Offer Purchased"},
		"subscription": {changes: []jsontest.Change{set("payment_type", "subscription")}, action: "Subscription Started", more: subscribed},
		"payment plan": {
			changes: []jsontest.Change{set("multipay_payments_made", 1), add("payment_plan_total_payments", 3)}, action: "Subscription Started",
			more: object{"subscriptionId": "501", "status": "active", "paymentPlanPayments": 3},
		},
		// Either count tells a plan by itself.
		"payment plan not paid yet": {
			changes: []jsontest.Change{add("payment_plan_total_payments", 3)}, action: "Subscription Started",
			more: object{"subscriptionId": "501", "status": "active", "paymentPlanPayments": 3},
		},
		"payment plan of unknown length": {
			changes: []jsontest.Change{set("multipay_payments_made", 1)}, action: "Subscription Started", more: subscribed,
		},
		"plan change": {
			changes: []jsontest.Change{set("payment_type", "subscription"), add("replaced_purchase_id", "400")}, action: "Subscription Changed",
			more: object{"subscriptionId": "501", "status": "active", "replacedPurchaseId": "400"},
		},
		"deactivated": {changes: []jsontest.Change{set("deactivated_at", "2025-08-01T00:00:00Z")}, action: "Offer Purchased"},
		"never done":  {changes: []jsontest.Change{add("status", "initialized")}, ignore: "the purchase was not completed"},
		"failed":      {changes: []jsontest.Change{add("status", "failed")}, ignore: "the purchase was not completed"},
	} {
		t.Run(name, func(t *testing.T) {
			body := samplePurchase
			if len(test.changes) != 0 {
				body = jsontest.Edit(t, body, test.changes...)
			}
			each(t, answering("GET /v1/purchases/501", reply{body: body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				response := resolve(t, executor, "purchase", "501")
				if test.ignore != "" {
					assertIgnored(t, test.ignore, response)
					return
				}
				assertFact(t, fact{
					action: test.action, id: "purchase:501", at: "2025-07-31T16:59:27.58Z", person: jane, properties: bought(test.more),
				}, response)
			})
		})
	}
}

func TestAPurchaseStillInitializedIsReadAgain(t *testing.T) {
	body := jsontest.Edit(t, samplePurchase, add("status", "initialized"), set("created_at", time.Now().UTC().Format(time.RFC3339)))
	each(t, answering("GET /v1/purchases/501", reply{body: body}), func(t *testing.T, executor integrations.Executor, s *api) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, resolve(t, executor, "purchase", "501").GetIssue().GetKind())
		assert.Equal(t, []string{"POST /v1/oauth/token", "GET /v1/sites/2", "GET /v1/purchases/501"}, s.calls)
	})
}

func TestACustomerThatNamesNoSite(t *testing.T) {
	bare := `{"data":{"id":"70","type":"customers","attributes":{"email":"jane@example.com"},"relationships":{"contact":{"data":{"id":"11"}}}}}`
	for name, test := range map[string]struct {
		contact, offer, reason string
	}{
		"nothing names one":   {contact: `{"data":{"id":"11"}}`},
		"its contact is gone": {},
		"its contact's":       {contact: `{"data":{"id":"11","relationships":{"site":{"data":{"id":"3"}}}}}`, reason: "the customer belongs to another site"},
		"its offer's":         {offer: `{"data":{"id":"90","attributes":{},"relationships":{"site":{"data":{"id":"3"}}}}}`, reason: "the offer belongs to another site"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(replies map[string]reply) {
				replies["GET /v1/purchases/501"] = reply{body: samplePurchase}
				replies["GET /v1/customers/70"] = reply{body: bare}
				if test.contact != "" {
					replies["GET /v1/contacts/11"] = reply{body: test.contact}
				}
				if test.offer != "" {
					replies["GET /v1/offers/90"] = reply{body: test.offer}
				}
			}, func(t *testing.T, executor integrations.Executor, s *api) {
				response := resolve(t, executor, "purchase", "501")
				assert.Contains(t, s.calls, "GET /v1/contacts/11")
				if test.reason != "" {
					assertIgnored(t, test.reason, response)
					return
				}
				assertFact(t, fact{
					action: "Offer Purchased", id: "purchase:501", at: "2025-07-31T16:59:27.58Z",
					person: object{"email": "jane@example.com"}, properties: bought(nil),
				}, response)
			})
		})
	}
}

func TestAPayment(t *testing.T) {
	paid := func(more object) object {
		properties := object{
			"invoiceId": "800", "currency": "USD", "purchaseId": "501", "subscriptionId": "501", "offerId": "90", "offerName": "Cake Pops 101",
		}
		maps.Copy(properties, more)
		return properties
	}
	sums := object{"total": json.Number("10.00"), "amountPaid": json.Number("10.00")}
	for name, test := range map[string]struct {
		body string
		want object
	}{
		"in dollars":          {sampleTransaction, paid(sums)},
		"no currency":         {jsontest.Edit(t, sampleTransaction, set("currency", nil)), paid(sums)},
		"no minor unit":       {jsontest.Edit(t, sampleTransaction, set("currency", "JPY")), paid(object{"currency": "JPY"})},
		"three decimals":      {jsontest.Edit(t, sampleTransaction, set("currency", "KWD")), paid(object{"currency": "KWD"})},
		"no hundredth in use": {jsontest.Edit(t, sampleTransaction, set("currency", "MGA")), paid(object{"currency": "MGA"})},
		"not a currency":      {jsontest.Edit(t, sampleTransaction, set("currency", "ZZZ")), paid(object{"currency": "ZZZ"})},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("GET /v1/transactions/800", reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				assertFact(t, fact{
					action: "Invoice Paid", id: "paid:800", at: "2025-07-31T17:10:19.285Z", person: jane, properties: test.want,
				}, resolve(t, executor, "payment_succeeded", "800"))
			})
		})
	}
}

func TestATransactionThatIsNotMoneyReceived(t *testing.T) {
	for name, change := range map[string]jsontest.Change{
		"failed": set("state", "failed"), "a refund": set("action", "refund"), "nothing": set("amount_in_cents", 0),
	} {
		t.Run(name, func(t *testing.T) {
			body := jsontest.Edit(t, sampleTransaction, change)
			each(t, answering("GET /v1/transactions/800", reply{body: body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				assertIgnored(t, "the transaction is not money received", resolve(t, executor, "payment_succeeded", "800"))
			})
		})
	}
}

func TestCourseProgress(t *testing.T) {
	progress := func(body string) func(map[string]reply) {
		return answering("GET /v1/course_progress", reply{body: body})
	}
	for name, want := range map[string]fact{
		"course_completed": {action: "Course Completed", id: "course_completed:55:70", at: "2025-08-02T09:00:00Z"},
		"course_started":   {action: "Course Started", id: "course_started:55:70", at: "2025-08-01T09:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			want.person, want.properties = jane, object{"courseId": "55", "courseName": "Baking"}
			each(t, progress(sampleProgress), func(t *testing.T, executor integrations.Executor, s *api) {
				assertFact(t, want, resolve(t, executor, name, "55:70"))
				assert.Equal(t, url.Values{"filter[product_id]": {"55"}, "filter[customer_id]": {"70"}}, s.queries["GET /v1/course_progress"])
			})
		})
	}
	t.Run("not completed", func(t *testing.T) {
		body := jsontest.Edit(t, sampleProgress, jsontest.Replace("/data/0/attributes/completed", false))
		each(t, progress(body), func(t *testing.T, executor integrations.Executor, _ *api) {
			assertIgnored(t, "the course is not completed", resolve(t, executor, "course_completed", "55:70"))
		})
	})
	t.Run("no progress", func(t *testing.T) {
		each(t, progress(listing()), func(t *testing.T, executor integrations.Executor, s *api) {
			got := resolve(t, executor, "course_completed", "55:70").GetIgnored()
			assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, got)
			assert.Equal(t, []string{"POST /v1/oauth/token", "GET /v1/sites/2", "GET /v1/course_progress"}, s.calls)
		})
	})
}

func TestACustomerWhosePurchaseIsNotReported(t *testing.T) {
	for name, test := range map[string]struct {
		change jsontest.Change
		reason string
	}{
		"of another site": {jsontest.Replace("/data/relationships/site/data/id", "3"), "the customer belongs to another site"},
		"no email":        {set("email", ""), "the customer has no email address"},
	} {
		t.Run(name, func(t *testing.T) {
			customer := jsontest.Edit(t, sampleCustomer, test.change)
			each(t, func(replies map[string]reply) {
				replies["GET /v1/purchases/501"] = reply{body: samplePurchase}
				replies["GET /v1/customers/70"] = reply{body: customer}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				assertIgnored(t, test.reason, resolve(t, executor, "purchase", "501"))
			})
		})
	}
}

func TestAPurchaseThatCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"missing":   {status: http.StatusNotFound, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"throttled": {status: http.StatusTooManyRequests, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("GET /v1/purchases/501", reply{status: test.status}), func(t *testing.T, executor integrations.Executor, s *api) {
				response := resolve(t, executor, "purchase", "501")
				assert.Equal(t, test.ignored, response.GetIgnored())
				assert.Equal(t, test.issue, response.GetIssue().GetKind())
				assert.Equal(t, []string{"POST /v1/oauth/token", "GET /v1/sites/2", "GET /v1/purchases/501"}, s.calls)
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, saved map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: 1, Id: "2", Access: integrations.ByCredentials(credentials)}, TopicId: "activity", Url: address, Active: active,
		VerificationSettings: saved,
	})
	require.NoError(t, err)
	return response
}

func hook(id, event, target string) object {
	return object{
		"id": id, "type": "hooks", "attributes": object{"event": event, "target_url": target},
		"relationships": object{"site": object{"data": object{"id": "2"}}},
	}
}

func TestSubscriptionMakesAWebhookOfEachEvent(t *testing.T) {
	present := listing(
		hook("1", "purchase", hooked),
		hook("2", "purchase", hooked),
		hook("3", "payment_succeeded", "https://example.com/hook?source=a&token=old"),
		hook("4", "tag_added", hooked),
		hook("5", "purchase", "https://example.com/another"),
	)
	saved := map[string]string{"webhookToken": secret}
	for name, test := range map[string]struct {
		present string
		active  bool
		saved   map[string]string
		// made are the events of the new webhooks.
		made    []string
		deleted []string
	}{
		"first":   {present: listing(), active: true, saved: saved, made: []string{"purchase", "payment_succeeded", "course_started", "course_completed"}},
		"again":   {present: present, active: true, saved: saved, made: []string{"payment_succeeded", "course_started", "course_completed"}, deleted: []string{"4", "3", "2"}},
		"removal": {present: present, deleted: []string{"4", "3", "2", "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(replies map[string]reply) {
				replies["GET /v1/hooks"] = reply{body: test.present}
				replies["POST /v1/hooks"] = reply{status: http.StatusCreated}
				for _, id := range []string{"1", "2", "3", "4", "5"} {
					replies["DELETE /v1/hooks/"+id] = reply{status: http.StatusNoContent}
				}
			}, func(t *testing.T, executor integrations.Executor, s *api) {
				response := subscribe(t, executor, test.active, test.saved)
				assert.Nil(t, response.GetIssue())
				assert.Empty(t, response.GetVerificationSettings())
				calls := []string{"POST /v1/oauth/token", "GET /v1/sites/2", "GET /v1/hooks"}
				calls = append(calls, slices.Repeat([]string{"POST /v1/hooks"}, len(test.made))...)
				for _, id := range test.deleted {
					calls = append(calls, "DELETE /v1/hooks/"+id)
				}
				assert.Equal(t, calls, s.calls)
				require.Len(t, s.bodies, len(test.made))
				for i, event := range test.made {
					jsontest.Same(t, []byte(s.bodies[i]), jsontest.Of(object{"data": object{
						"type": "hooks", "attributes": object{"event": event, "target_url": hooked},
						"relationships": object{"site": object{"data": object{"type": "sites", "id": "2"}}},
					}}))
				}
			})
		})
	}
}

func TestAKeyThatIsRefusedAWebhook(t *testing.T) {
	each(t, answering("POST /v1/hooks", reply{status: http.StatusForbidden}), func(t *testing.T, executor integrations.Executor, s *api) {
		response := subscribe(t, executor, true, map[string]string{"webhookToken": secret})
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, response.GetIssue().GetKind())
		assert.Empty(t, response.GetVerificationSettings())
		assert.Contains(t, s.calls, "POST /v1/hooks")
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(kajabi.New(&http.Client{Transport: &api{replies: account(), queries: map[string]url.Values{}}})))
	integrationstest.SettingsVersions(t, registry, kajabi.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: kajabi.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, "2", report.GetAccountId())
		})
}

func TestAPageWithoutItsContactsIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body     string
		issue    v1.IssueKind
		complete bool
	}{
		"empty":   {listing(), v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
		"missing": {`{"links":{}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("GET /v1/contacts", reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "")
				assert.Equal(t, test.issue, page.GetIssue().GetKind())
				assert.Equal(t, test.complete, page.GetComplete())
			})
		})
	}
}
