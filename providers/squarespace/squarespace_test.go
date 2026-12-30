package squarespace_test

import (
	_ "embed"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/squarespace"
	"google.golang.org/protobuf/proto"
)

var (
	//go:embed testdata/contacts.json
	sampleContacts string
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/transactions.json
	sampleTransactions string
)

const siteID = "5863f6faf7e0abc3cf95ce3a"

var credentials = map[string]string{"apiKey": "example-key"}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers by path, and keeps what it was asked.
type api struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "api.squarespace.com" ||
		req.Header.Get("Authorization") != "Bearer example-key" || req.Header.Get("User-Agent") == "" {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.URL.Path)
	s.queries = append(s.queries, req.URL.RawQuery)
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

func site(orders, transactions string) func(*http.Request) reply {
	return func(req *http.Request) reply {
		switch req.URL.Path {
		case "/1.0/authorization/website":
			return reply{body: `{"id":"` + siteID + `","url":"https://example.com"}`}
		case "/v1/contacts":
			return reply{body: sampleContacts}
		case "/1.0/commerce/orders":
			return reply{body: `{"result":[` + orders + `],"pagination":{"hasNextPage":false}}`}
		case "/1.0/commerce/transactions":
			return reply{body: transactions}
		}
		return reply{status: 404}
	}
}

func plain() func(*http.Request) reply { return site(sampleOrder, sampleTransactions) }

func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			if err := registry.Register(squarespace.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: squarespace.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func page(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) (*v1.ReadImportPageResponse, error) {
	t.Helper()
	mode := "backfill"
	if stream == "contacts" {
		mode = "all"
	}
	return executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: squarespace.ID, SettingsVersion: 1, Id: siteID, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	response, err := page(t, executor, stream, checkpoint, window)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

var (
	past    = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}
	changes = &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.5Z", UpdatedUntil: "2026-12-01T11:00:00Z"}
)

func window(stream string) *v1.ImportReadWindow {
	if stream == "contacts" {
		return nil
	}
	return past
}

func TestTheSiteIsTheAccount(t *testing.T) {
	each(t, plain(), func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor)
		if report.GetAccountId() != siteID || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetImportStreams()) != 2 {
			t.Errorf("report = %v", report)
		}
	})
	each(t, func(req *http.Request) reply {
		if req.URL.Path == "/1.0/authorization/website" {
			return reply{body: `{"id":"another"}`}
		}
		return reply{status: 500}
	}, func(t *testing.T, executor integrations.Executor, s *api) {
		for _, stream := range []string{"contacts", "orders"} {
			if got := read(t, executor, stream, "", window(stream)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("%s = %v", stream, got)
			}
		}
		if len(s.calls) != 2 {
			t.Errorf("calls = %v", s.calls)
		}
	})
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	answer := plain()
	each(t, func(req *http.Request) reply {
		if req.URL.Path == "/1.0/commerce/transactions" {
			return reply{status: 403}
		}
		return answer(req)
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor)
		streams := report.GetImportStreams()
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || streams[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE ||
			streams[1].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("report = %v", report)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused key": {reply{status: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"bad request": {reply{status: 400}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(*http.Request) reply { return test.reply }, func(t *testing.T, executor integrations.Executor, s *api) {
				if report := check(t, executor); report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" {
					t.Errorf("report = %v", report)
				}
				for _, stream := range []string{"contacts", "orders"} {
					got := read(t, executor, stream, "", window(stream))
					if got.GetIssue().GetKind() != test.want || got.GetComplete() || len(got.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, got)
					}
				}
				if len(s.calls) != 3 {
					t.Errorf("calls = %v", s.calls)
				}
			})
		})
	}
}

func TestContactsAndTheirConsent(t *testing.T) {
	each(t, plain(), func(t *testing.T, executor integrations.Executor, _ *api) {
		got := read(t, executor, "contacts", "", nil)
		operations := got.GetOperations()
		if !got.GetComplete() || len(operations) != 4 {
			t.Fatalf("page = %v", got)
		}
		joined, left, never := operations[0].GetCustomer(), operations[1].GetCustomer(), operations[2].GetCustomer()
		if joined.GetEmail() != "jane@example.com" || joined.GetLocale() != "en-US" || joined.GetFirstName() != "Jane" ||
			joined.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED ||
			joined.GetEmailSubscription().GetRecordedAt().AsTime().Format("2006-01-02") != "2024-08-25" {
			t.Errorf("joined = %v", joined)
		}
		if left.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED ||
			left.GetEmailSubscription().GetRecordedAt().AsTime().Format("2006-01-02") != "2024-09-01" {
			t.Errorf("left = %v", left)
		}
		if never.GetEmailSubscription() != nil {
			t.Errorf("never = %v", never)
		}
		gone := operations[3].GetCustomer().GetEmailSubscription()
		if gone.GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED || gone.GetRecordedAt() != nil {
			t.Errorf("gone = %v", gone)
		}
	})
}

func TestPagesToTheEnd(t *testing.T) {
	answer := plain()
	paged := func(req *http.Request) reply {
		if req.URL.Path == "/1.0/authorization/website" {
			return answer(req)
		}
		key := map[string]string{"/v1/contacts": "contacts", "/1.0/commerce/orders": "result"}[req.URL.Path]
		if req.URL.Query().Get("cursor") == "" {
			return reply{body: `{"` + key + `":[],"pagination":{"hasNextPage":true,"nextPageCursor":"abc"}}`}
		}
		return reply{body: `{"` + key + `":[],"pagination":{"hasNextPage":false}}`}
	}
	each(t, paged, func(t *testing.T, executor integrations.Executor, s *api) {
		for _, stream := range []struct {
			name, next string
			window     *v1.ImportReadWindow
		}{
			{"contacts", "cursor=abc&pageSize=200", nil},
			// A cursor of orders goes alone.
			{"orders", "cursor=abc", changes},
		} {
			first := read(t, executor, stream.name, "", stream.window)
			if first.GetComplete() || string(first.GetCheckpoint()) != "abc" {
				t.Fatalf("%s = %v", stream.name, first)
			}
			if stream.name == "orders" {
				got := s.queries[len(s.queries)-1]
				for _, part := range []string{"modifiedAfter=2026-12-01T09%3A59%3A59.500Z", "modifiedBefore=2026-12-01T11%3A00%3A01.000Z", "PARTIALLY_PAID"} {
					if !strings.Contains(got, part) {
						t.Errorf("query %s lacks %s", got, part)
					}
				}
			}
			if second := read(t, executor, stream.name, "abc", stream.window); !second.GetComplete() {
				t.Errorf("%s = %v", stream.name, second)
			}
			if got := s.queries[len(s.queries)-1]; got != stream.next {
				t.Errorf("query = %s", got)
			}
		}
	})
}

func orderOf(t *testing.T, got *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	if got.GetIssue().GetKind() != 0 || len(got.GetOperations()) != 1 {
		t.Fatalf("page = %v", got)
	}
	return got.GetOperations()[0].GetEvent().GetOrder()
}

func TestAPastOrder(t *testing.T) {
	each(t, plain(), func(t *testing.T, executor integrations.Executor, s *api) {
		order := orderOf(t, read(t, executor, "orders", "", past))
		want := &v1.Order{
			ExternalId: "585d498fdee9f31a60284a37", OccurredAt: "2026-03-03T15:58:07.187Z", UpdatedAt: "2026-03-04T10:00:00Z",
			Currency: "USD", Total: "49.00", Email: "jane@example.com",
			Lines: []*v1.OrderLine{{
				ProductId: "565c8f3da7c8a3cf71d5fd0a", VariantId: "88c16ee4-547b-445e-a392-bded9991ae30", Name: "Journal",
				Sku: "SQ3381024", Quantity: "2", UnitPrice: "24.50",
			}},
		}
		if !proto.Equal(order, want) {
			t.Errorf("order = %v", order)
		}
		if len(s.calls) != 2 {
			t.Errorf("an order without refunds asked for %v", s.calls)
		}
	})
}

func orderWith(replacements ...string) string {
	return strings.NewReplacer(replacements...).Replace(sampleOrder)
}

var someRefunded = orderWith(`"value": "0.00"`, `"value": "10.00"`)

func TestRefunds(t *testing.T) {
	each(t, site(someRefunded, sampleTransactions), func(t *testing.T, executor integrations.Executor, s *api) {
		order := orderOf(t, read(t, executor, "orders", "", past))
		want := &v1.OrderRefund{ExternalId: "cfdb6b87-64bf-461a-b48b-eca7bd2389fc", OccurredAt: "2026-03-04T10:00:00Z", Total: "10.00"}
		if len(order.GetRefunds()) != 1 || !proto.Equal(order.GetRefunds()[0], want) {
			t.Errorf("order = %v", order)
		}
		if got := s.queries[len(s.queries)-1]; got != "orderId=585d498fdee9f31a60284a37" {
			t.Errorf("query = %s", got)
		}
	})
	for _, state := range []string{"REFUND_PENDING", "REFUND_FAILED"} {
		unsettled := strings.Replace(someRefunded, `"paymentState": "PAID"`, `"paymentState": "`+state+`"`, 1)
		each(t, site(unsettled, sampleTransactions), func(t *testing.T, executor integrations.Executor, s *api) {
			if order := orderOf(t, read(t, executor, "orders", "", past)); len(order.GetRefunds()) != 0 || len(s.calls) != 2 {
				t.Errorf("%s: %v after %v", state, order, s.calls)
			}
		})
	}
	other := strings.Replace(sampleTransactions, `"585d498fdee9f31a60284a37"`, `"other"`, 1)
	each(t, site(someRefunded, other), func(t *testing.T, executor integrations.Executor, _ *api) {
		if _, err := page(t, executor, "orders", "", past); err == nil || strings.Contains(err.Error(), "jane@") {
			t.Errorf("another order's refunds: %v", err)
		}
	})
}

func TestWhichOrdersAreReported(t *testing.T) {
	const paidState = `"paymentState": "PAID"`
	for name, test := range map[string]struct {
		order              string
		reported, canceled bool
	}{
		"paid":                    {sampleOrder, true, false},
		"partly paid":             {orderWith(paidState, `"paymentState": "PARTIALLY_PAID"`), true, false},
		"refunded":                {orderWith(paidState, `"paymentState": "REFUNDED"`), true, false},
		"refund failed":           {orderWith(paidState, `"paymentState": "REFUND_FAILED"`), true, false},
		"refund pending":          {orderWith(paidState, `"paymentState": "REFUND_PENDING"`), true, false},
		"cancelled after payment": {orderWith(`"PENDING"`, `"CANCELED"`), true, true},
		"not charged":             {orderWith(paidState, `"paymentState": "NOT_CHARGED"`), false, false},
		"authorized":              {orderWith(paidState, `"paymentState": "AUTHORIZED"`), false, false},
		"pending":                 {orderWith(paidState, `"paymentState": "PENDING"`), false, false},
		"failed":                  {orderWith(paidState, `"paymentState": "FAILED"`), false, false},
		"test order":              {orderWith(`"testmode": false`, `"testmode": true`), false, false},
		"free":                    {orderWith(`"value": "49.00"`, `"value": "0.00"`), false, false},
		"nobody named":            {orderWith(`"customerEmail": "jane@example.com",`, ""), false, false},
		"placed after the start":  {orderWith(`"createdOn": "2026-03-03`, `"createdOn": "2027-03-03`), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, site(test.order, sampleTransactions), func(t *testing.T, executor integrations.Executor, _ *api) {
				got := read(t, executor, "orders", "", past)
				if !got.GetComplete() || got.GetIssue().GetKind() != 0 || (len(got.GetOperations()) == 1) != test.reported {
					t.Fatalf("page = %v", got)
				}
				if test.reported && (orderOf(t, got).GetCancelledAt() != "") != test.canceled {
					t.Errorf("page = %v", got)
				}
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsNamed(t *testing.T) {
	each(t, site(orderWith(`"modifiedOn": "2026-03-04T10:00:00Z",`, ""), sampleTransactions),
		func(t *testing.T, executor integrations.Executor, _ *api) {
			skipped := read(t, executor, "orders", "", past).GetOperations()[0].GetSkipped()
			if skipped.GetExternalId() != "585d498fdee9f31a60284a37" || skipped.GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
				t.Errorf("skipped = %v", skipped)
			}
		})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(squarespace.New(&http.Client{Transport: &api{answer: plain()}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, squarespace.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: squarespace.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != siteID {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

// The list may be left out when it is empty, so the pagination tells a page from another answer.
func TestAPageWithoutItsPaginationIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"contacts":[],"result":[],"pagination":{"hasNextPage":false}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			answer := func(req *http.Request) reply {
				if req.URL.Path == "/1.0/authorization/website" {
					return reply{body: `{"id":"` + siteID + `"}`}
				}
				return reply{body: test.body}
			}
			each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
				for _, stream := range []string{"contacts", "orders"} {
					got := read(t, executor, stream, "", window(stream))
					if got.GetIssue().GetKind() != test.want || got.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) || len(got.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, got)
					}
				}
			})
		})
	}
}
