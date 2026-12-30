package retailcrm_test

import (
	_ "embed"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/retailcrm"
	"google.golang.org/protobuf/proto"
)

//go:embed testdata/order.json
var sampleOrder string

const host = "example.retailcrm.ru"

var credentials = map[string]string{"account": host, "apiKey": "example-key"}

const (
	settings = `{"success":true,"settings":{"timezone":{"value":"Europe/Moscow"}}}`
	statuses = `{"success":true,"statuses":{"complete":{"group":"complete"},"cancel-other":{"group":"cancel"}}}`
	sites    = `{"success":true,"sites":{"main":{"currency":"RUR"}}}`
	empty    = `{"success":true,"pagination":{"totalCount":0,"totalPageCount":0},"orders":[],"customers":[],"history":[]}`
)

type reply struct {
	status  int
	body    string
	failure error
}

// api answers the paths below /api/v5 and keeps what it was asked.
type api struct {
	answer func(path string, query url.Values) reply
	calls  []string
	query  []url.Values
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	// The technical domain is stated without a key, and every other method takes it.
	key := "example-key"
	if req.URL.Path == "/api/system-info" {
		key = ""
	}
	if req.URL.Scheme != "https" || !slices.Contains([]string{host, "example.simla.com"}, req.URL.Host) || req.Method != http.MethodGet ||
		req.Header.Get("X-API-KEY") != key {
		return nil, errors.New("unexpected host or key")
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v5")
	s.calls = append(s.calls, path)
	s.query = append(s.query, req.URL.Query())
	r := s.answer(path, req.URL.Query())
	if path == "/api/system-info" && r.body == empty {
		r.body = `{"success":true,"technicalUrl":"https://abc123.rcrm-io.ru"}`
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

// books answers the settings and the reference books, and the rest with other.
func books(other func(path string, query url.Values) reply) func(string, url.Values) reply {
	return func(path string, query url.Values) reply {
		switch path {
		case "/settings":
			return reply{body: settings}
		case "/reference/statuses":
			return reply{body: statuses}
		case "/reference/sites":
			return reply{body: sites}
		}
		return other(path, query)
	}
}

func fixed(r reply) func(string, url.Values) reply {
	return func(string, url.Values) reply { return r }
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, answer func(string, url.Values) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			if err := registry.Register(retailcrm.New(&http.Client{Transport: s})); err != nil {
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
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: retailcrm.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestEveryDomainOfTheServiceIsAccepted(t *testing.T) {
	registry := executor.NewRegistry()
	provider := retailcrm.New(&http.Client{Transport: &api{answer: fixed(reply{status: http.StatusInternalServerError})}})
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	for _, domain := range []string{"retailcrm.ru", "retailcrm.pro", "retailcrm.es", "retailcrm.io", "simla.com", "simla.io", "rcrm-io.ru"} {
		report := check(t, registry, map[string]string{"account": "example." + domain, "apiKey": "example-key"})
		if report.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatal(domain, report)
		}
	}
}

func TestAnAccountWithoutATechnicalDomainIsNotNamed(t *testing.T) {
	answer := books(func(path string, _ url.Values) reply {
		if path == "/api/system-info" {
			return reply{body: `{"success":true,"technicalUrl":"https://elsewhere.example.com"}`}
		}
		return reply{body: empty}
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, credentials); report.AccountId != "" || report.Access != v1.CheckState_CHECK_STATE_UNKNOWN {
			t.Fatal(report)
		}
	})
}

func request(stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: retailcrm.ID, SettingsVersion: 1, Id: host, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), request(stream, checkpoint, window))
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCheckConnection(t *testing.T) {
	each(t, books(func(string, url.Values) reply { return reply{body: empty} }), func(t *testing.T, executor integrations.Executor, s *api) {
		report := check(t, executor, credentials)
		if report.Access != v1.CheckState_CHECK_STATE_AVAILABLE || report.AccountId != "abc123.rcrm-io.ru" || len(report.ImportStreams) != 2 {
			t.Fatal(report)
		}
		if other := check(t, executor, map[string]string{"account": "example.simla.com", "apiKey": "example-key"}); other.AccountId != report.AccountId {
			t.Fatal(other)
		}
		for _, wrong := range []string{"example.com", "example.retailcrm.ru.example.com", "a@example.retailcrm.ru", "example.retailcrm.ru/x", "localhost"} {
			report := check(t, executor, map[string]string{"account": wrong, "apiKey": "a"})
			if report.Issue.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Fatal(wrong, report)
			}
		}
		if len(s.calls) != 10 {
			t.Fatal(s.calls)
		}
	})
	denied := books(func(path string, _ url.Values) reply {
		if path == "/customers" {
			return reply{status: http.StatusForbidden, body: `{"success":false,"errorMsg":"Access denied."}`}
		}
		return reply{body: empty}
	})
	each(t, denied, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, credentials)
		if report.ImportStreams[0].Issue.GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || report.ImportStreams[1].Issue.GetKind() != 0 {
			t.Fatal(report)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for _, test := range []struct {
		reply reply
		issue v1.IssueKind
	}{
		{reply{status: 403, body: `{"success":false,"errorMsg":"Wrong \"apiKey\" value."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		{reply{status: 403, body: `{"success":false,"errorMsg":"Access denied."}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		{reply{status: 404, body: `{"success":false,"errorMsg":"Account does not exist."}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{reply{status: 404, body: `<html>`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{reply{status: 302}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		{reply{status: 503, body: `<html>`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		{reply{failure: errors.New("cut")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, _ *api) {
			if report := check(t, executor, credentials); report.Issue.GetKind() != test.issue {
				t.Fatal(test.reply.status, report)
			}
			if page := read(t, executor, "customers", "", nil); page.Issue.GetKind() != test.issue {
				t.Fatal(test.reply.status, page)
			}
		})
	}
}

func TestCustomersAreReadToTheEnd(t *testing.T) {
	answer := books(func(_ string, query url.Values) reply {
		if query.Get("page") == "1" {
			return reply{body: `{"success":true,"pagination":{"totalCount":101,"totalPageCount":2},"customers":[
				{"id":5,"email":"laura@example.com","firstName":"Laura","lastName":"Smith","phones":[{"number":"8 900"},{"number":"+7 (900) 000-00-00"}],"customerSubscriptions":[{"subscribed":true}]},
				{"id":6,"email":"ann@example.com","phones":[{"number":"8 (900) 000-00-00"}],"emailMarketingUnsubscribedAt":"2026-02-01 10:00:00"}]}`}
		}
		return reply{body: `{"success":true,"pagination":{"totalCount":101,"totalPageCount":2},"customers":[{"id":7}]}`}
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		first := read(t, executor, "customers", "", nil)
		if first.Complete || len(first.Operations) != 2 {
			t.Fatal(first)
		}
		laura, ann := first.Operations[0].GetCustomer(), first.Operations[1].GetCustomer()
		if laura.EmailSubscription != nil || laura.Phone != "+79000000000" {
			t.Fatal(laura)
		}
		if ann.Phone != "+79000000000" {
			t.Fatal(ann)
		}
		if ann.EmailSubscription.GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED ||
			ann.EmailSubscription.GetRecordedAt().AsTime().Format("15:04") != "07:00" {
			t.Fatal(ann)
		}
		last := read(t, executor, "customers", string(first.Checkpoint), nil)
		if !last.Complete || len(last.Operations) != 1 {
			t.Fatal(last)
		}
		// The list grew shorter: the page before is read again.
		back := read(t, executor, "customers", `{"p":2,"t":150}`, nil)
		if back.Complete || len(back.Operations) != 0 || string(back.Checkpoint) != `{"p":1,"t":101}` {
			t.Fatal(back, string(back.Checkpoint))
		}
		// 250 records fewer fill three pages.
		far := read(t, executor, "customers", `{"p":5,"t":351}`, nil)
		if string(far.Checkpoint) != `{"p":2,"t":101}` {
			t.Fatal(far, string(far.Checkpoint))
		}
		if s.query[1].Get("limit") != "100" {
			t.Fatal(s.query)
		}
	})
}

func TestChangedOrdersAreReadFromTheHistory(t *testing.T) {
	cancelled := strings.Replace(sampleOrder, `"status": "complete"`, `"status": "cancel-other"`, 1)
	unpaid := `{"id":72,"createdAt":"2026-03-01 09:00:00","status":"complete"}`
	answer := books(func(path string, query url.Values) reply {
		switch {
		case path == "/orders/history" && query.Get("filter[sinceId]") == "":
			return reply{body: `{"success":true,"pagination":{"totalPageCount":2},"history":[
				{"id":10,"createdAt":"2026-03-03 10:00:00","order":{"id":71}},
				{"id":11,"createdAt":"2026-03-03 11:00:00","order":{"id":72}},
				{"id":12,"createdAt":"2026-03-03 12:00:00","order":{"id":71}}]}`}
		case path == "/orders/history":
			return reply{body: `{"success":true,"pagination":{"totalPageCount":9},"history":[
				{"id":12,"createdAt":"2026-03-03 12:00:00","order":{"id":71}},
				{"id":13,"createdAt":"2026-03-05 12:00:00","order":{"id":99}}]}`}
		}
		return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"orders":[` + cancelled + `,` + unpaid + `]}`}
	})
	window := &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00.5Z"}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", window)
		if page.Complete || len(page.Operations) != 1 || string(page.Checkpoint) != `{"s":12}` {
			t.Fatal(page, string(page.Checkpoint))
		}
		want := &v1.Order{
			ExternalId: "71", OccurredAt: "2026-03-01T10:00:00+03:00", UpdatedAt: "2026-03-03T12:00:00+03:00",
			CancelledAt: "2026-03-02T12:00:00+03:00", Currency: "RUB", Total: "310.5", Email: "laura@example.com",
			Lines: []*v1.OrderLine{{VariantId: "12", Name: "Shirt (Red)", Quantity: "2", UnitPrice: "150"}},
		}
		if order := page.Operations[0].GetEvent().GetOrder(); !proto.Equal(order, want) {
			t.Fatal(order)
		}
		if first := s.query[1].Encode(); first != (url.Values{"limit": {"50"}, "filter[startDate]": {"2026-03-03 03:00:00"}, "filter[endDate]": {"2026-03-04 03:00:01"}}).Encode() {
			t.Fatal(first)
		}
		if ids := s.query[2]["filter[ids][]"]; !slices.Equal(ids, []string{"71", "72"}) {
			t.Fatal(ids)
		}
		s.query, s.calls = nil, nil
		last := read(t, executor, "orders", string(page.Checkpoint), window)
		if !last.Complete || len(last.Operations) != 0 || len(s.calls) != 2 {
			t.Fatal(last, s.calls)
		}
		if next := s.query[1].Encode(); next != (url.Values{"limit": {"50"}, "filter[sinceId]": {"12"}}).Encode() {
			t.Fatal(next)
		}
	})
}

func TestACancelledAndRefundedOrder(t *testing.T) {
	refunded := func(id, status string) string {
		return `{"id":` + id + `,"createdAt":"2026-03-01 09:00:00","statusUpdatedAt":"2026-03-03 09:00:00","status":"` + status + `","currency":"RUB","totalSumm":100,
			"payments":{"5":{"status":"returned","paidAt":"2026-03-01 10:00:00"},"6":{"status":"not-paid","paidAt":"2026-03-09 10:00:00"}}}`
	}
	future := `{"id":83,"createdAt":"2026-03-01 09:00:00","fullPaidAt":"2099-01-01 10:00:00","status":"complete","currency":"RUB","totalSumm":100}`
	answer := books(func(path string, _ url.Values) reply {
		if path == "/orders/history" {
			return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[
				{"id":1,"createdAt":"2026-03-03 09:00:00","order":{"id":81}},
				{"id":2,"createdAt":"2026-03-03 09:00:00","order":{"id":82}},
				{"id":3,"createdAt":"2026-03-03 09:00:00","order":{"id":83}}]}`}
		}
		return reply{body: `{"success":true,"pagination":{"totalCount":3,"totalPageCount":1},"orders":[` +
			refunded("81", "cancel-other") + `,` + refunded("82", "complete") + `,` + future + `]}`}
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00Z"})
		if len(page.Operations) != 2 {
			t.Fatal(page)
		}
		order := page.Operations[0].GetEvent().GetOrder()
		if order.GetExternalId() != "81" || order.GetOccurredAt() != "2026-03-01T10:00:00+03:00" ||
			order.GetCancelledAt() != "2026-03-03T09:00:00+03:00" || order.GetUpdatedAt() != "2026-03-03T09:00:00+03:00" {
			t.Fatal(order)
		}
		if order := page.Operations[1].GetEvent().GetOrder(); order.GetUpdatedAt() != "2026-03-03T09:00:00+03:00" {
			t.Fatal(order)
		}
		full := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
		if len(full.Operations) != 0 {
			t.Fatal(full)
		}
	})
}

func TestChangedCustomers(t *testing.T) {
	answer := books(func(path string, _ url.Values) reply {
		if path == "/customers/history" {
			return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[{"id":3,"createdAt":"2026-03-03 10:00:00","customer":{"id":5}}]}`}
		}
		return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"customers":[{"id":5,"email":"laura@example.com"}]}`}
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "customers", "", &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00Z"})
		if !page.Complete || len(page.Operations) != 1 || page.Operations[0].GetCustomer().ExternalId != "5" {
			t.Fatal(page)
		}
	})
}

func TestPastOrders(t *testing.T) {
	// No currency of its own: the store's one is used. No payments come as an array.
	bare := `{"id":73,"fullPaidAt":"2026-03-01 11:00:00","site":"main","totalSumm":100,"payments":[]}`
	broken := `{"id":74,"fullPaidAt":"2026-03-01 11:00:00","site":"other","totalSumm":100}`
	answer := books(func(string, url.Values) reply {
		return reply{body: `{"success":true,"pagination":{"totalCount":3,"totalPageCount":1},"orders":[` + sampleOrder + `,` + bare + `,` + broken + `]}`}
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
		if !page.Complete || len(page.Operations) != 3 || page.Operations[2].GetSkipped().GetExternalId() != "74" {
			t.Fatal(page)
		}
		if order := page.Operations[1].GetEvent().GetOrder(); order.GetCurrency() != "RUB" || order.GetUpdatedAt() != "2026-03-01T11:00:00+03:00" {
			t.Fatal(order)
		}
		if s.query[1].Get("filter[fullPaidAtTo]") != "2026-04-02" || s.query[1].Get("limit") != "50" {
			t.Fatal(s.query[1])
		}
		if old := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-03-01T00:00:00Z"}); len(old.Operations) != 1 {
			t.Fatal(old)
		}
	})
}

func TestAnswersThatCannotBeTrustedFailThePage(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00Z"}
	for name, answer := range map[string]func(string, url.Values) reply{
		"no zone of the account's": fixed(reply{body: `{"success":true,"settings":{"timezone":{"value":"Local"}},"private":"private-value"}`}),
		"history out of order": books(func(string, url.Values) reply {
			return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[{"id":3,"createdAt":"2026-03-03 10:00:00"},{"id":2,"createdAt":"2026-03-03 10:00:00"}]}`}
		}),
		"records not asked for": books(func(path string, _ url.Values) reply {
			if path == "/orders/history" {
				return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[{"id":3,"createdAt":"2026-03-03 10:00:00","order":{"id":5}}]}`}
			}
			return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"orders":[{"id":6}]}`}
		}),
	} {
		each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
			_, err := executor.ReadImportPage(t.Context(), request("orders", "", window))
			if err == nil || strings.Contains(err.Error(), "private-value") {
				t.Fatal(name, err)
			}
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	client := &http.Client{Transport: &api{answer: books(func(string, url.Values) reply { return reply{body: empty} })}}
	if err := registry.Register(retailcrm.New(client)); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, retailcrm.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if report := check(t, executor, example.Account); report.Access != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatal(report)
		}
	})
}

func TestAPageWithoutItsPaginationIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{"success":true}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {empty, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, books(func(string, url.Values) reply { return reply{body: test.body} }), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "customers", "", nil)
				if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) ||
					len(page.GetOperations()) != 0 || len(page.GetCheckpoint()) != 0 {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}
