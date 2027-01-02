package insales_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/insales"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

//go:embed testdata/order.json
var sampleOrder string

const (
	host   = "example.myinsales.ru"
	secret = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	hook   = "https://app.example.com/hooks/example?source=a"
)

var (
	credentials  = map[string]string{"shop": host, "apiId": "example-identifier", "apiPassword": "example-password"}
	verification = map[string]string{"webhookToken": secret}
	// beforeApril is the window of a Backfill that the sample order is in.
	beforeApril = &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"}
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// hooked is the address of the webhook with a token.
func hooked(token string) string {
	return "https://app.example.com/hooks/example?" + url.Values{"source": {"a"}, "token": {token}}.Encode()
}

type reply struct {
	status int
	body   string
}

// api answers "METHOD /path" of the shop and keeps what it was asked.
type api struct {
	answer func(req *http.Request) reply
	calls  []string
	query  []url.Values
	bodies []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	id, password, _ := req.BasicAuth()
	if req.URL.Scheme != "https" || req.URL.Host != host || id != "example-identifier" || password != "example-password" {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return nil, errors.New("unexpected host or key")
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.Path)
	s.query = append(s.query, req.URL.Query())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	r := s.answer(req)
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(insales.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: insales.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func importRequest(stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: insales.ID, SettingsVersion: 1, Id: host, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(stream, checkpoint, window))
	require.NoError(t, err)
	return page
}

func TestCheckConnection(t *testing.T) {
	each(t, fixed(reply{body: `[]`}), func(t *testing.T, executor integrations.Executor, s *api) {
		report := check(t, executor, credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		assert.Equal(t, host, report.GetAccountId())
		assert.Len(t, report.GetImportStreams(), 2)
		assert.Len(t, report.GetSubscriptionTopics(), 1)
		assert.Equal(t, []string{"GET /admin/orders.json", "GET /admin/clients.json"}, s.calls)
	})
}

func TestAHostThatIsNoShopIsNotCalled(t *testing.T) {
	for name, shop := range map[string]string{
		"another domain":         "example.com",
		"a shop's host within":   "example.myinsales.ru.example.com",
		"a user before the host": "a@example.myinsales.ru",
		"an address":             "https://example.myinsales.ru",
		"no domain":              "localhost",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: `[]`}), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, map[string]string{"shop": shop, "apiId": "example-identifier", "apiPassword": "example-password"})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, report.GetIssue().GetKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		issue  v1.IssueKind
	}{
		"refused key": {http.StatusUnauthorized, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no shop":     {http.StatusNotFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":    {http.StatusFound, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{status: test.status}), func(t *testing.T, executor integrations.Executor, _ *api) {
				report := check(t, executor, credentials)
				assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
			})
		})
	}
}

func TestCustomersAreReadToTheEnd(t *testing.T) {
	answer := func(req *http.Request) reply {
		switch req.URL.Query().Get("from_id") {
		case "":
			// A new client is subscribed by default, so the flag says nothing.
			return reply{body: `[{"id":5,"email":"laura@example.com","phone":"+7 (900) 000-00-00","name":"Laura","surname":"Smith","subscribe":true,"type":"Client::Individual","updated_at":"2026-03-01T10:00:00.000+03:00"},
				{"id":9,"email":null,"name":"Example LLC","subscribe":false,"type":"Client::Juridical","updated_at":"2026-03-01T10:00:00.000+03:00"}]`}
		case "9":
			// The record the read stands at comes again when the service keeps finer times than it writes.
			return reply{body: `[{"id":9,"name":"Example LLC","type":"Client::Juridical","updated_at":"2026-03-01T10:00:00.000+03:00"},
				{"id":2,"email":"new@example.com","phone":"8 (900) 000-00-00","name":"New","updated_at":"2026-03-01T10:00:01.000+03:00"}]`}
		default:
			return reply{body: `[]`}
		}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		var customers []*v1.Customer
		checkpoint, complete := "", false
		for range 5 {
			page := read(t, executor, "customers", checkpoint, nil)
			require.Nil(t, page.GetIssue())
			for _, operation := range page.GetOperations() {
				customers = append(customers, operation.GetCustomer())
			}
			if complete = page.GetComplete(); complete {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		assert.True(t, complete)
		assert.Empty(t, cmp.Diff([]*v1.Customer{
			{ExternalId: "5", Email: "laura@example.com", Phone: "+79000000000", FirstName: "Laura", LastName: "Smith"},
			{ExternalId: "9"},
			{ExternalId: "2", Email: "new@example.com", Phone: "+79000000000", FirstName: "New"},
		}, customers, protocmp.Transform()))
		assert.Equal(t, []url.Values{
			{"per_page": {"50"}, "updated_since": {"1970-01-01 00:00:00 +00:00"}},
			{"per_page": {"50"}, "updated_since": {"2026-03-01 07:00:00 +00:00"}, "from_id": {"9"}},
			{"per_page": {"50"}, "updated_since": {"2026-03-01 07:00:01 +00:00"}, "from_id": {"2"}},
		}, s.query)
	})
}

func TestAPeriodEndsTheRead(t *testing.T) {
	body := `[{"id":1,"updated_at":"2026-03-01T10:00:00.000+03:00"},{"id":2,"updated_at":"2026-03-02T10:00:00.000+03:00"}]`
	each(t, fixed(reply{body: body}), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "customers", "", &v1.ImportReadWindow{UpdatedFrom: "2026-03-01T07:00:00Z", UpdatedUntil: "2026-03-02T07:00:00Z"})
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 1)
		assert.Equal(t, "1", page.GetOperations()[0].GetCustomer().GetExternalId())
		require.Len(t, s.query, 1)
		assert.Equal(t, "2026-03-01 07:00:00 +00:00", s.query[0].Get("updated_since"))
	})
}

// standing is the checkpoint of a read that stands at the record 1.
const standing = `{"u":"2026-03-01T10:00:00Z","i":1}`

func TestAPageOutOfOrderOrWithNothingNewFails(t *testing.T) {
	for name, body := range map[string]string{
		"out of order":        `[{"id":2,"updated_at":"2026-03-02T10:00:00Z"},{"id":1,"updated_at":"2026-03-01T10:00:00Z"}]`,
		"a full page of old":  old(50),
		"no time of a change": `[{"id":1}]`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: body}), func(t *testing.T, executor integrations.Executor, s *api) {
				_, err := executor.ReadImportPage(t.Context(), importRequest("customers", standing, nil))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{"GET /admin/clients.json"}, s.calls)
			})
		})
	}
}

func TestAnErrorInPlaceOfAPageIsNotShown(t *testing.T) {
	each(t, fixed(reply{body: `{"error":"private-value"}`}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "customers", standing, nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, page.GetIssue().GetKind())
		assert.NotContains(t, page.String(), "private-value")
	})
}

// old is a page of records changed before the checkpoint.
func old(count int) string {
	return jsontest.Of(lo.Times(count, func(id int) object {
		return object{"id": id + 1, "updated_at": "2026-02-01T10:00:00Z"}
	}))
}

func TestAShortPageWithNothingNewEndsTheRead(t *testing.T) {
	each(t, fixed(reply{body: old(49)}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "customers", standing, nil)
		assert.True(t, page.GetComplete())
		assert.Empty(t, page.GetOperations())
	})
}

func TestACancelledOrderThatWasPaid(t *testing.T) {
	for _, status := range []string{"declined", "returned"} {
		t.Run(status, func(t *testing.T) {
			order := jsontest.Edit(t, sampleOrder, jsontest.Replace("/fulfillment_status", status), jsontest.Replace("/financial_status", "pending"))
			each(t, fixed(reply{body: jsontest.Of(list{json.RawMessage(order)})}), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", beforeApril)
				require.Len(t, page.GetOperations(), 1)
				assert.Equal(t, "2026-03-02T12:00:00+03:00", page.GetOperations()[0].GetEvent().GetOrder().GetCancelledAt())
			})
		})
	}
}

func TestPastOrders(t *testing.T) {
	rows := jsontest.Of(list{
		json.RawMessage(sampleOrder),
		object{"id": 72, "updated_at": "2026-03-02T12:00:01.000+03:00", "financial_status": "pending"},
		object{"id": 73, "updated_at": "2026-03-02T12:00:02.000+03:00", "financial_status": "paid", "paid_at": nil},
		object{
			"id": 74, "created_at": "2026-03-01T08:00:00.000+03:00", "updated_at": "2026-03-02T12:00:03.000+03:00", "financial_status": "paid",
			"paid_at": nil, "currency_code": "RUR", "total_price": 5,
		},
	})
	answer := func(req *http.Request) reply {
		if req.URL.Query().Get("from_id") != "" {
			return reply{body: `[]`}
		}
		return reply{body: rows}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", beforeApril)
		assert.False(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 3)
		assert.Empty(t, cmp.Diff(&v1.Order{
			ExternalId: "71", OccurredAt: "2026-03-01T10:00:00+03:00", UpdatedAt: "2026-03-02T12:00:00+03:00",
			Currency: "RUB", Total: "310.0", Email: "laura@example.com",
			Lines: []*v1.OrderLine{{ProductId: "11", VariantId: "12", Name: "Shirt (Red)", Sku: "423", Quantity: "2", UnitPrice: "100.0"}},
		}, page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
		undated := &v1.SkippedRecord{ExternalId: "73", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}
		assert.Empty(t, cmp.Diff(undated, page.GetOperations()[1].GetSkipped(), protocmp.Transform()))
		placed := page.GetOperations()[2].GetEvent().GetOrder()
		assert.Equal(t, "74", placed.GetExternalId())
		assert.Equal(t, "2026-03-01T08:00:00+03:00", placed.GetOccurredAt())

		last := read(t, executor, "orders", string(page.GetCheckpoint()), beforeApril)
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetOperations())
		require.Len(t, s.query, 2)
		assert.Equal(t, "74", s.query[1].Get("from_id"))

		// An order without a time is named whatever the bound is.
		early := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-03-01T00:00:00Z"})
		require.Len(t, early.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(undated, early.GetOperations()[0].GetSkipped(), protocmp.Transform()))
	})
}

func TestAThrottledImport(t *testing.T) {
	each(t, fixed(reply{status: http.StatusTooManyRequests}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", beforeApril)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, page.GetIssue().GetKind())
	})
}

func verify(t *testing.T, executor integrations.Executor, address, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: insales.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: verification,
	})
	require.NoError(t, err)
	return response
}

func TestACallbackNamesItsOrder(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		response := verify(t, executor, hooked(secret), sampleOrder)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
		references := response.GetBusinessEvents().GetNotificationReferences()
		require.Len(t, references, 1)
		assert.Equal(t, "71", references[0].GetId())
		assert.NotEmpty(t, references[0].GetDeliveryId())
		assert.Empty(t, s.calls)
	})
}

func TestACallbackIsRefused(t *testing.T) {
	for name, test := range map[string]struct {
		address, body string
		want          v1.CallbackOutcome
	}{
		"no token":       {hook, sampleOrder, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another token":  {hooked("wrong"), sampleOrder, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"not JSON":       {hooked(secret), `<order/>`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"no id":          {hooked(secret), `{}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"id with a path": {hooked(secret), `{"id":"../1"}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				response := verify(t, executor, test.address, test.body)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				// The address carries the empty token, which is all that an empty secret asks of it.
				reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: insales.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: hooked(""),
					Body: []byte(sampleOrder), Settings: settings,
				})
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: insales.ID, SettingsVersion: 1, Id: host, Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: "order", Id: "71", DeliveryId: "order:1"},
	})
	require.NoError(t, err)
	return response
}

func TestResolvingACancelledOrder(t *testing.T) {
	declined := jsontest.Edit(t, sampleOrder, jsontest.Replace("/fulfillment_status", "declined"))
	each(t, fixed(reply{body: declined}), func(t *testing.T, executor integrations.Executor, s *api) {
		items := resolve(t, executor).GetOperations().GetItems()
		require.Len(t, items, 1)
		order := items[0].GetOrder()
		assert.Equal(t, "71", order.GetExternalId())
		assert.Equal(t, "2026-03-02T12:00:00+03:00", order.GetUpdatedAt())
		assert.Equal(t, order.GetUpdatedAt(), order.GetCancelledAt())
		assert.Equal(t, []string{"GET /admin/orders/71.json"}, s.calls)
	})
}

func TestResolvingAnUnpaidOrder(t *testing.T) {
	// It lacks nothing but the payment, so nothing else leaves it out.
	unpaid := jsontest.Edit(t, sampleOrder, jsontest.Replace("/financial_status", "pending"))
	each(t, fixed(reply{body: unpaid}), func(t *testing.T, executor integrations.Executor, _ *api) {
		items := resolve(t, executor).GetOperations().GetItems()
		require.Len(t, items, 1)
		assert.Equal(t, "the order was not paid", items[0].GetIgnore().GetReason())
	})
}

func TestResolvingWithoutAnOrder(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"deleted":   {status: http.StatusNotFound, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"throttled": {status: http.StatusTooManyRequests, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{status: test.status}), func(t *testing.T, executor integrations.Executor, _ *api) {
				got := resolve(t, executor)
				assert.Equal(t, test.ignored, got.GetIgnored())
				assert.Equal(t, test.issue, got.GetIssue().GetKind())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: insales.ID, SettingsVersion: 1, Id: host, Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: hook, Active: active,
		VerificationSettings: verification,
	})
	require.NoError(t, err)
	return response
}

// webhooks lists what the store has and answers every change with another reply.
func webhooks(present string, change reply) func(*http.Request) reply {
	return func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: present}
		}
		return change
	}
}

func TestSubscription(t *testing.T) {
	present := jsontest.Of(list{
		object{"id": 1, "topic": "orders/create", "address": hooked(secret)},
		object{"id": 2, "topic": "orders/update", "address": hooked("older")},
		object{"id": 3, "topic": "orders/update", "address": "https://other.example.com/hook"},
	})
	for name, test := range map[string]struct {
		active bool
		calls  []string
		// made is the topic of each webhook created.
		made []string
	}{
		"kept":     {true, []string{"GET /admin/webhooks.json", "POST /admin/webhooks.json", "DELETE /admin/webhooks/2.json"}, []string{"orders/update"}},
		"released": {false, []string{"GET /admin/webhooks.json", "DELETE /admin/webhooks/2.json", "DELETE /admin/webhooks/1.json"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, webhooks(present, reply{status: http.StatusCreated, body: `{}`}), func(t *testing.T, executor integrations.Executor, s *api) {
				response := subscribe(t, executor, test.active)
				assert.Nil(t, response.GetIssue())
				assert.Empty(t, response.GetVerificationSettings())
				assert.Equal(t, test.calls, s.calls)
				require.Len(t, s.bodies, len(test.made))
				for i, topic := range test.made {
					jsontest.Same(t, []byte(s.bodies[i]), jsontest.Of(object{
						"webhook": object{"address": hooked(secret), "topic": topic, "format_type": "json"},
					}))
				}
			})
		})
	}
}

func TestARefusedWebhook(t *testing.T) {
	each(t, webhooks(`[]`, reply{status: http.StatusUnprocessableEntity}), func(t *testing.T, executor integrations.Executor, _ *api) {
		response := subscribe(t, executor, true)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, response.GetIssue().GetKind())
		assert.Empty(t, response.GetVerificationSettings())
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(insales.New(&http.Client{Transport: &api{answer: fixed(reply{body: `[]`})}})))
	integrationstest.SettingsVersions(t, registry, insales.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, example.Account).GetAccess())
	})
}

func TestAPageWithoutItsListIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"empty":     {`[]`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"an object": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"null":      {`null`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "customers", "", nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
			})
		})
	}
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: insales.ID, SettingsVersion: 1, Id: "other.myinsales.ru", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "customers", SyncMode: "all"})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "orders", Url: hook, Active: true, VerificationSettings: verification})
			return reply.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: another, Reference: &v1.NotificationReference{Kind: "order", Id: "100", DeliveryId: "order:x"}})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}
