package insales_test

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/insales"
	"google.golang.org/protobuf/proto"
)

//go:embed testdata/order.json
var sampleOrder string

const (
	host   = "example.myinsales.ru"
	secret = "a-long-random-token"
	hook   = "https://app.example.com/hooks/example?source=a"
	hooked = hook + "&token=" + secret
)

var credentials = map[string]string{"shop": host, "apiId": "example-identifier", "apiPassword": "example-password"}

type reply struct {
	status  int
	body    string
	failure error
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
		return nil, errors.New("unexpected host or key")
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.Path)
	s.query = append(s.query, req.URL.Query())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	r := s.answer(req)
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

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := integrations.NewRegistry()
			if err := registry.Register(insales.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: insales.ID, SettingsVersion: 1, Credentials: credentials,
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: insales.ID, SettingsVersion: 1, AccountId: host, StreamId: stream, SyncMode: mode,
		Credentials: credentials, Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCheckConnection(t *testing.T) {
	each(t, fixed(reply{body: `[]`}), func(t *testing.T, executor integrations.Executor, s *api) {
		report := check(t, executor, credentials)
		if report.Access != v1.CheckState_CHECK_STATE_AVAILABLE || report.AccountId != host || len(report.ImportStreams) != 2 || len(report.SubscriptionTopics) != 1 {
			t.Fatal(report)
		}
		for _, shop := range []string{"example.com", "example.myinsales.ru.example.com", "a@example.myinsales.ru", "https://example.myinsales.ru", "localhost"} {
			wrong := map[string]string{"shop": shop, "apiId": "a", "apiPassword": "b"}
			if report := check(t, executor, wrong); report.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Fatal(shop, report)
			}
		}
		if len(s.calls) != 2 {
			t.Fatal(s.calls)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for _, test := range []struct {
		reply reply
		state v1.CheckState
		issue v1.IssueKind
	}{
		{reply{status: 401}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{reply{status: 403}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{reply{status: 404}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{reply{status: 302}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{reply{status: 429}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
		{reply{status: 504}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{reply{body: `<html>`}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		{reply{failure: errors.New("cut")}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, _ *api) {
			if report := check(t, executor, credentials); report.Access != test.state || report.Issue.GetKind() != test.issue {
				t.Fatal(test.reply.status, report)
			}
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
				{"id":2,"email":"new@example.com","name":"New","updated_at":"2026-03-01T10:00:01.000+03:00"}]`}
		default:
			return reply{body: `[]`}
		}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		var ids []string
		checkpoint := ""
		for range 5 {
			page := read(t, executor, "customers", checkpoint, nil)
			for _, operation := range page.Operations {
				customer := operation.GetCustomer()
				ids = append(ids, customer.ExternalId)
				if customer.EmailSubscription != nil {
					t.Fatal(customer)
				}
				if customer.ExternalId == "5" && (customer.Phone != "+79000000000" || customer.LastName != "Smith") {
					t.Fatal(customer)
				}
				if customer.ExternalId == "9" && customer.FirstName != "" {
					t.Fatal(customer)
				}
			}
			if page.Complete {
				break
			}
			checkpoint = string(page.Checkpoint)
		}
		if !slices.Equal(ids, []string{"5", "9", "2"}) || len(s.query) != 3 {
			t.Fatal(ids, s.query)
		}
		if first := s.query[0]; first.Get("updated_since") != "1970-01-01 00:00:00 +00:00" || first.Has("from_id") {
			t.Fatal(first)
		}
		if next := s.query[1]; next.Get("updated_since") != "2026-03-01 07:00:00 +00:00" || next.Get("per_page") != "50" {
			t.Fatal(next)
		}
	})
}

func TestAPeriodEndsTheRead(t *testing.T) {
	body := `[{"id":1,"updated_at":"2026-03-01T10:00:00.000+03:00"},{"id":2,"updated_at":"2026-03-02T10:00:00.000+03:00"}]`
	each(t, fixed(reply{body: body}), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "customers", "", &v1.ImportReadWindow{UpdatedFrom: "2026-03-01T07:00:00Z", UpdatedUntil: "2026-03-02T07:00:00Z"})
		if !page.Complete || len(page.Operations) != 1 || s.query[0].Get("updated_since") != "2026-03-01 07:00:00 +00:00" {
			t.Fatal(page, s.query)
		}
	})
}

func TestAPageOutOfOrderOrWithNothingNewFails(t *testing.T) {
	for _, body := range []string{
		`[{"id":2,"updated_at":"2026-03-02T10:00:00Z"},{"id":1,"updated_at":"2026-03-01T10:00:00Z"}]`,
		old(50),
		`[{"id":1}]`,
		`{"error":"private-value"}`,
	} {
		each(t, fixed(reply{body: body}), func(t *testing.T, executor integrations.Executor, _ *api) {
			page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
				ProviderId: insales.ID, SettingsVersion: 1, AccountId: host, StreamId: "customers", SyncMode: "all", Credentials: credentials,
				Checkpoint: []byte(`{"u":"2026-03-01T10:00:00Z","i":1}`),
			})
			if err == nil && page.Issue.GetKind() == 0 {
				t.Fatal(body, page)
			}
			if err != nil && strings.Contains(err.Error(), "private-value") {
				t.Fatal(err)
			}
		})
	}
}

// old is a page of records changed before the checkpoint.
func old(count int) string {
	var rows []string
	for id := range count {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"updated_at":"2026-02-01T10:00:00Z"}`, id+1))
	}
	return "[" + strings.Join(rows, ",") + "]"
}

func TestAShortPageWithNothingNewEndsTheRead(t *testing.T) {
	each(t, fixed(reply{body: old(49)}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "customers", `{"u":"2026-03-01T10:00:00Z","i":1}`, nil)
		if !page.Complete || len(page.Operations) != 0 {
			t.Fatal(page)
		}
	})
}

func TestACancelledOrderThatWasPaid(t *testing.T) {
	for _, status := range []string{"declined", "returned"} {
		body := strings.Replace(sampleOrder, `"fulfillment_status": "new"`, `"fulfillment_status": "`+status+`"`, 1)
		body = strings.Replace(body, `"financial_status": "paid"`, `"financial_status": "pending"`, 1)
		each(t, fixed(reply{body: "[" + body + "]"}), func(t *testing.T, executor integrations.Executor, _ *api) {
			page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
			if len(page.Operations) != 1 || page.Operations[0].GetEvent().GetOrder().GetCancelledAt() == "" {
				t.Fatal(status, page)
			}
		})
	}
}

func TestPastOrders(t *testing.T) {
	unpaid := `{"id":72,"updated_at":"2026-03-02T12:00:01.000+03:00","financial_status":"pending"}`
	placed := `{"id":74,"created_at":"2026-03-01T08:00:00.000+03:00","updated_at":"2026-03-02T12:00:03.000+03:00","financial_status":"paid","paid_at":null,"currency_code":"RUR","total_price":5}`
	undated := `{"id":73,"updated_at":"2026-03-02T12:00:02.000+03:00","financial_status":"paid","paid_at":null}`
	answer := func(req *http.Request) reply {
		if req.URL.Query().Get("from_id") != "" {
			return reply{body: `[]`}
		}
		return reply{body: "[" + sampleOrder + "," + unpaid + "," + undated + "," + placed + "]"}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
		if page.Complete || len(page.Operations) != 3 || page.Operations[1].GetSkipped().GetExternalId() != "73" ||
			page.Operations[2].GetEvent().GetOrder().GetOccurredAt() != "2026-03-01T08:00:00+03:00" {
			t.Fatal(page)
		}
		want := &v1.Order{
			ExternalId: "71", OccurredAt: "2026-03-01T10:00:00+03:00", UpdatedAt: "2026-03-02T12:00:00+03:00",
			Currency: "RUB", Total: "310.0", Email: "laura@example.com",
			Lines: []*v1.OrderLine{{ProductId: "11", VariantId: "12", Name: "Shirt (Red)", Sku: "423", Quantity: "2", UnitPrice: "100.0"}},
		}
		if order := page.Operations[0].GetEvent().GetOrder(); !proto.Equal(order, want) {
			t.Fatal(order)
		}
		if last := read(t, executor, "orders", string(page.Checkpoint), &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"}); !last.Complete {
			t.Fatal(last)
		}
		if old := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-03-01T00:00:00Z"}); len(old.Operations) != 1 {
			t.Fatal(old)
		}
	})
	each(t, fixed(reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"}); page.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Fatal(page)
		}
	})
}

func callback(url, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		ProviderId: insales.ID, SettingsVersion: 1, Method: http.MethodPost, Url: url, Body: []byte(body),
		Settings: map[string]string{"webhookToken": secret},
	}
}

func TestCallbacks(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		verify := func(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
			response, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		response := verify(callback(hooked, sampleOrder))
		references := response.GetBusinessEvents().GetNotificationReferences()
		if response.Outcome != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || len(references) != 1 || references[0].Id != "71" || references[0].DeliveryId == "" {
			t.Fatal(response)
		}
		for _, address := range []string{hook, hook + "&token=wrong"} {
			if got := verify(callback(address, sampleOrder)); got.Outcome != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Fatal(got)
			}
		}
		for _, body := range []string{`<order/>`, `{}`, `{"id":"../1"}`} {
			if got := verify(callback(hooked, body)); got.Outcome != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
				t.Fatal(body, got)
			}
		}
		if len(s.calls) != 0 {
			t.Fatal(s.calls)
		}
	})
}

func TestResolvingAnOrder(t *testing.T) {
	resolve := func(t *testing.T, executor integrations.Executor) *v1.ResolveNotificationResponse {
		t.Helper()
		response, err := executor.(integrations.NotificationResolver).ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			ProviderId: insales.ID, SettingsVersion: 1, AccountId: host, Credentials: credentials,
			Reference: &v1.NotificationReference{Kind: "order", Id: "71", DeliveryId: "order:1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	declined := strings.Replace(sampleOrder, `"fulfillment_status": "new"`, `"fulfillment_status": "declined"`, 1)
	each(t, fixed(reply{body: declined}), func(t *testing.T, executor integrations.Executor, s *api) {
		order := resolve(t, executor).GetOperations().GetItems()[0].GetOrder()
		if order.GetCancelledAt() != order.GetUpdatedAt() || order.GetExternalId() != "71" || s.calls[0] != "GET /admin/orders/71.json" {
			t.Fatal(order, s.calls)
		}
	})
	each(t, fixed(reply{body: `{"id":71,"financial_status":"pending"}`}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if resolve(t, executor).GetOperations().GetItems()[0].GetIgnore() == nil {
			t.Fatal("an unpaid order was reported")
		}
	})
	each(t, fixed(reply{status: 404}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor).GetIgnored(); got != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Fatal(got)
		}
	})
	each(t, fixed(reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor).Issue.GetKind(); got != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Fatal(got)
		}
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		ProviderId: insales.ID, SettingsVersion: 1, AccountId: host, TopicId: "orders", Url: hook, Active: active,
		Credentials: credentials, VerificationSettings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestSubscription(t *testing.T) {
	hooks := `[{"id":1,"topic":"orders/create","address":"` + hooked + `"},
		{"id":2,"topic":"orders/update","address":"` + hook + `&token=older"},
		{"id":3,"topic":"orders/update","address":"https://other.example.com/hook"}]`
	answer := func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: hooks}
		}
		return reply{status: http.StatusCreated, body: `{}`}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		response := subscribe(t, executor, true, map[string]string{"webhookToken": secret})
		if response.Issue.GetKind() != 0 || response.VerificationSettings["webhookToken"] != secret {
			t.Fatal(response)
		}
		want := []string{"GET /admin/webhooks.json", "DELETE /admin/webhooks/2.json", "POST /admin/webhooks.json"}
		if !slices.Equal(s.calls, want) || !strings.Contains(s.bodies[0], `"topic":"orders/update"`) || !strings.Contains(s.bodies[0], `"format_type":"json"`) {
			t.Fatal(s.calls, s.bodies)
		}
		s.calls = nil
		subscribe(t, executor, false, map[string]string{"webhookToken": secret})
		want = []string{"GET /admin/webhooks.json", "DELETE /admin/webhooks/1.json", "DELETE /admin/webhooks/2.json"}
		if !slices.Equal(s.calls, want) {
			t.Fatal(s.calls)
		}
		if first := subscribe(t, executor, true, nil); len(first.VerificationSettings["webhookToken"]) < 16 {
			t.Fatal(first)
		}
	})
	refused := func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: `[]`}
		}
		return reply{status: http.StatusUnprocessableEntity}
	}
	each(t, refused, func(t *testing.T, executor integrations.Executor, _ *api) {
		response := subscribe(t, executor, true, nil)
		if response.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || response.VerificationSettings["webhookToken"] == "" {
			t.Fatal(response)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(insales.New(&http.Client{Transport: &api{answer: fixed(reply{body: `[]`})}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, insales.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if report := check(t, executor, example.Account); report.Access != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatal(report)
		}
	})
}
