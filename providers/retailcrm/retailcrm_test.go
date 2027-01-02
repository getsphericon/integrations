package retailcrm_test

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
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/retailcrm"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

// api answers the paths below /api/v5 at its hosts and keeps what it was asked.
type api struct {
	hosts  []string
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
	if req.URL.Scheme != "https" || !slices.Contains(s.hosts, req.URL.Host) || req.Method != http.MethodGet ||
		req.Header.Get("X-API-KEY") != key {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return nil, errors.New("unexpected host or key")
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v5")
	s.calls = append(s.calls, path)
	s.query = append(s.query, req.URL.Query())
	r := s.answer(path, req.URL.Query())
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

// nothing is an account with no orders and no customers.
func nothing(path string, _ url.Values) reply {
	if path == "/api/system-info" {
		return reply{body: `{"success":true,"technicalUrl":"https://abc123.rcrm-io.ru"}`}
	}
	return reply{body: empty}
}

func fixed(r reply) func(string, url.Values) reply {
	return func(string, url.Values) reply { return r }
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, answer func(string, url.Values) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{hosts: []string{host, "example.simla.com"}, answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(retailcrm.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
	return report
}

func TestEveryDomainOfTheServiceIsAccepted(t *testing.T) {
	for _, domain := range []string{"retailcrm.ru", "retailcrm.pro", "retailcrm.es", "retailcrm.io", "simla.com", "simla.io", "rcrm-io.ru"} {
		t.Run(domain, func(t *testing.T) {
			each(t, books(nothing), func(t *testing.T, executor integrations.Executor, s *api) {
				s.hosts = []string{"example." + domain}
				report := check(t, executor, map[string]string{"account": "example." + domain, "apiKey": "example-key"})
				assert.Nil(t, report.GetIssue())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
		})
	}
}

func TestAnAccountWithoutATechnicalDomainIsNotNamed(t *testing.T) {
	answer := books(func(path string, query url.Values) reply {
		if path == "/api/system-info" {
			return reply{body: `{"success":true,"technicalUrl":"https://elsewhere.example.com"}`}
		}
		return nothing(path, query)
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, credentials)
		assert.Empty(t, report.GetAccountId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, report.GetAccess())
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
	require.NoError(t, err)
	return page
}

func TestEveryAddressOfAnAccountNamesIt(t *testing.T) {
	each(t, books(nothing), func(t *testing.T, executor integrations.Executor, s *api) {
		for _, typed := range []string{host, "example.simla.com"} {
			t.Run(typed, func(t *testing.T) {
				s.calls = nil
				report := check(t, executor, map[string]string{"account": typed, "apiKey": "example-key"})
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
				assert.Equal(t, "abc123.rcrm-io.ru", report.GetAccountId())
				assert.Len(t, report.GetImportStreams(), 2)
				assert.Equal(t, []string{"/settings", "/orders", "/reference/statuses", "/customers", "/api/system-info"}, s.calls)
			})
		}
	})
}

func TestAnAddressOutsideTheServiceIsRefused(t *testing.T) {
	each(t, books(nothing), func(t *testing.T, executor integrations.Executor, s *api) {
		for name, typed := range map[string]string{
			"another domain":         "example.com",
			"a domain that looks so": "example.retailcrm.ru.example.com",
			"a user":                 "a@example.retailcrm.ru",
			"a path":                 "example.retailcrm.ru/x",
			"a local name":           "localhost",
		} {
			t.Run(name, func(t *testing.T) {
				report := check(t, executor, map[string]string{"account": typed, "apiKey": "a"})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, report.GetIssue().GetKind())
			})
		}
		assert.Empty(t, s.calls)
	})
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	denied := books(func(path string, query url.Values) reply {
		if path == "/customers" {
			return reply{status: http.StatusForbidden, body: `{"success":false,"errorMsg":"Access denied."}`}
		}
		return nothing(path, query)
	})
	each(t, denied, func(t *testing.T, executor integrations.Executor, _ *api) {
		streams := check(t, executor, credentials).GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "customers", streams[0].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[0].GetIssue().GetKind())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Nil(t, streams[1].GetIssue())
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		issue v1.IssueKind
	}{
		"refused key":   {reply{status: 403, body: `{"success":false,"errorMsg":"Wrong \"apiKey\" value."}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no permission": {reply{status: 403, body: `{"success":false,"errorMsg":"Access denied."}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no account":    {reply{status: 404, body: `{"success":false,"errorMsg":"Account does not exist."}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"no API there":  {reply{status: 404, body: `<html>`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":      {reply{status: 302}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":     {reply{status: 503, body: `<html>`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"no answer":     {reply{failure: errors.New("cut")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, _ *api) {
				assert.Equal(t, test.issue, check(t, executor, credentials).GetIssue().GetKind())
				assert.Equal(t, test.issue, read(t, executor, "customers", "", nil).GetIssue().GetKind())
			})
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
		assert.False(t, first.GetComplete())
		require.Len(t, first.GetOperations(), 2)
		laura, ann := first.GetOperations()[0].GetCustomer(), first.GetOperations()[1].GetCustomer()
		assert.Equal(t, "5", laura.GetExternalId())
		assert.Equal(t, "+79000000000", laura.GetPhone())
		assert.Nil(t, laura.GetEmailSubscription())
		assert.Equal(t, "6", ann.GetExternalId())
		assert.Equal(t, "+79000000000", ann.GetPhone())
		assert.Equal(t, v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, ann.GetEmailSubscription().GetState())
		assert.Equal(t, "2026-02-01T07:00:00Z", ann.GetEmailSubscription().GetRecordedAt().AsTime().Format(time.RFC3339))
		require.Equal(t, []string{"/settings", "/customers"}, s.calls)
		assert.Equal(t, url.Values{"limit": {"100"}, "page": {"1"}}, s.query[1])
		last := read(t, executor, "customers", string(first.GetCheckpoint()), nil)
		assert.True(t, last.GetComplete())
		require.Len(t, last.GetOperations(), 1)
		assert.Equal(t, "7", last.GetOperations()[0].GetCustomer().GetExternalId())
		// The list grew shorter: the page before is read again.
		back := read(t, executor, "customers", `{"p":2,"t":150}`, nil)
		assert.False(t, back.GetComplete())
		assert.Empty(t, back.GetOperations())
		jsontest.Same(t, back.GetCheckpoint(), `{"p":1,"t":101}`)
		// 250 records fewer fill three pages.
		far := read(t, executor, "customers", `{"p":5,"t":351}`, nil)
		jsontest.Same(t, far.GetCheckpoint(), `{"p":2,"t":101}`)
	})
}

// onePage is the answer with all the orders there are.
func onePage(orders ...any) reply {
	return reply{body: jsontest.Of(object{
		"success": true, "pagination": object{"totalCount": len(orders), "totalPageCount": 1}, "orders": append(list{}, orders...),
	})}
}

func TestChangedOrdersAreReadFromTheHistory(t *testing.T) {
	cancelled := jsontest.Edit(t, sampleOrder, jsontest.Replace("/status", "cancel-other"))
	const unpaid = `{"id":72,"createdAt":"2026-03-01 09:00:00","status":"complete"}`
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
		return onePage(json.RawMessage(cancelled), json.RawMessage(unpaid))
	})
	window := &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00.5Z"}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", window)
		assert.False(t, page.GetComplete())
		jsontest.Same(t, page.GetCheckpoint(), `{"s":12}`)
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(&v1.Order{
			ExternalId: "71", OccurredAt: "2026-03-01T10:00:00+03:00", UpdatedAt: "2026-03-03T12:00:00+03:00",
			CancelledAt: "2026-03-02T12:00:00+03:00", Currency: "RUB", Total: "310.5", Email: "laura@example.com",
			Lines: []*v1.OrderLine{{VariantId: "12", Name: "Shirt (Red)", Quantity: "2", UnitPrice: "150"}},
		}, page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
		require.Equal(t, []string{"/settings", "/orders/history", "/orders", "/reference/statuses"}, s.calls)
		assert.Equal(t, url.Values{
			"limit": {"50"}, "filter[startDate]": {"2026-03-03 03:00:00"}, "filter[endDate]": {"2026-03-04 03:00:01"},
		}, s.query[1])
		assert.Equal(t, url.Values{"limit": {"50"}, "filter[ids][]": {"71", "72"}}, s.query[2])

		s.query, s.calls = nil, nil
		last := read(t, executor, "orders", string(page.GetCheckpoint()), window)
		assert.True(t, last.GetComplete())
		assert.Empty(t, last.GetOperations())
		require.Equal(t, []string{"/settings", "/orders/history"}, s.calls)
		assert.Equal(t, url.Values{"limit": {"50"}, "filter[sinceId]": {"12"}}, s.query[1])
	})
}

func TestACancelledAndRefundedOrder(t *testing.T) {
	refunded := func(id int, status string) object {
		return object{
			"id": id, "createdAt": "2026-03-01 09:00:00", "statusUpdatedAt": "2026-03-03 09:00:00", "status": status, "currency": "RUB", "totalSumm": 100,
			"payments": object{
				"5": object{"status": "returned", "paidAt": "2026-03-01 10:00:00"}, "6": object{"status": "not-paid", "paidAt": "2026-03-09 10:00:00"},
				"7": object{"status": "not-paid", "paidAt": "2026-02-28 10:00:00"},
			},
		}
	}
	const future = `{"id":83,"createdAt":"2026-03-01 09:00:00","fullPaidAt":"2099-01-01 10:00:00","status":"complete","currency":"RUB","totalSumm":100}`
	answer := books(func(path string, _ url.Values) reply {
		if path == "/orders/history" {
			return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[
				{"id":1,"createdAt":"2026-03-03 09:00:00","order":{"id":81}},
				{"id":2,"createdAt":"2026-03-03 09:00:00","order":{"id":82}},
				{"id":3,"createdAt":"2026-03-03 09:00:00","order":{"id":83}}]}`}
		}
		return onePage(refunded(81, "cancel-other"), refunded(82, "complete"), json.RawMessage(future))
	})
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00Z"})
		require.Len(t, page.GetOperations(), 2)
		order := page.GetOperations()[0].GetEvent().GetOrder()
		assert.Equal(t, "81", order.GetExternalId())
		assert.Equal(t, "2026-03-01T10:00:00+03:00", order.GetOccurredAt())
		assert.Equal(t, "2026-03-03T09:00:00+03:00", order.GetCancelledAt())
		assert.Equal(t, "2026-03-03T09:00:00+03:00", order.GetUpdatedAt())
		ahead := page.GetOperations()[1].GetEvent().GetOrder()
		assert.Equal(t, "83", ahead.GetExternalId())
		assert.Equal(t, "2026-03-03T09:00:00+03:00", ahead.GetUpdatedAt())

		full := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
		assert.True(t, full.GetComplete())
		assert.Empty(t, full.GetOperations())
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
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 1)
		assert.Equal(t, "5", page.GetOperations()[0].GetCustomer().GetExternalId())
	})
}

func TestPastOrders(t *testing.T) {
	const (
		// No currency of its own: the store's one is used. No payments come as an array.
		bare   = `{"id":73,"fullPaidAt":"2026-03-01 11:00:00","site":"main","totalSumm":100,"payments":[]}`
		broken = `{"id":74,"fullPaidAt":"2026-03-01 11:00:00","site":"other","totalSumm":100}`
	)
	answer := books(fixed(onePage(json.RawMessage(sampleOrder), json.RawMessage(bare), json.RawMessage(broken))))
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-04-01T00:00:00Z"})
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 3)
		assert.Equal(t, "71", page.GetOperations()[0].GetEvent().GetOrder().GetExternalId())
		order := page.GetOperations()[1].GetEvent().GetOrder()
		assert.Equal(t, "73", order.GetExternalId())
		assert.Equal(t, "RUB", order.GetCurrency())
		assert.Equal(t, "2026-03-01T11:00:00+03:00", order.GetUpdatedAt())
		assert.Equal(t, "74", page.GetOperations()[2].GetSkipped().GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, page.GetOperations()[2].GetSkipped().GetReason())
		require.Equal(t, []string{"/settings", "/orders", "/reference/statuses", "/reference/sites"}, s.calls)
		assert.Equal(t, url.Values{"filter[fullPaidAtTo]": {"2026-04-02"}, "limit": {"50"}, "page": {"1"}}, s.query[1])
		// The two paid after the bound are left out, and the one that cannot be recorded is still named.
		old := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-03-01T00:00:00Z"})
		require.Len(t, old.GetOperations(), 1)
		assert.Equal(t, "74", old.GetOperations()[0].GetSkipped().GetExternalId())
	})
}

func TestAnswersThatCannotBeTrustedFailThePage(t *testing.T) {
	window := &v1.ImportReadWindow{UpdatedFrom: "2026-03-03T00:00:00Z", UpdatedUntil: "2026-03-04T00:00:00Z"}
	for name, test := range map[string]struct {
		answer func(string, url.Values) reply
		calls  []string
	}{
		"no zone of the account's": {
			fixed(reply{body: `{"success":true,"settings":{"timezone":{"value":"Local"}},"private":"private-value"}`}),
			[]string{"/settings"},
		},
		"history out of order": {
			books(fixed(reply{body: `{"success":true,"pagination":{"totalPageCount":1},"private":"private-value","history":[
				{"id":3,"createdAt":"2026-03-03 10:00:00"},{"id":2,"createdAt":"2026-03-03 10:00:00"}]}`})),
			[]string{"/settings", "/orders/history"},
		},
		"records not asked for": {
			books(func(path string, _ url.Values) reply {
				if path == "/orders/history" {
					return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"history":[{"id":3,"createdAt":"2026-03-03 10:00:00","order":{"id":5}}]}`}
				}
				return reply{body: `{"success":true,"pagination":{"totalPageCount":1},"orders":[{"id":6,"email":"private-value"}]}`}
			}),
			[]string{"/settings", "/orders/history", "/orders"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.answer, func(t *testing.T, executor integrations.Executor, s *api) {
				_, err := executor.ReadImportPage(t.Context(), request("orders", "", window))
				// The executor keeps the adapter's own error to itself, so the last call shows what it gave up on.
				require.ErrorContains(t, err, "failed")
				assert.NotContains(t, err.Error(), "private-value")
				assert.Equal(t, test.calls, s.calls)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	client := &http.Client{Transport: &api{hosts: []string{host}, answer: books(nothing)}}
	require.NoError(t, registry.Register(retailcrm.New(client)))
	integrationstest.SettingsVersions(t, registry, retailcrm.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, example.Account).GetAccess())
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
			each(t, books(fixed(reply{body: test.body})), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "customers", "", nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
				assert.Empty(t, page.GetOperations())
				assert.Empty(t, page.GetCheckpoint())
			})
		})
	}
}
