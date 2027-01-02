package teachable_test

import (
	_ "embed"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/teachable"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

var (
	//go:embed testdata/transactions.json
	sampleTransactions string
	//go:embed testdata/user.json
	sampleUser string
	//go:embed testdata/webhook_transaction.json
	sampleSale string
	//go:embed testdata/webhook_enrollment.json
	sampleEnrollment string
)

const (
	address = "https://example.com/hook?token=a-long-webhook-token"
	// salesPage is what the import asks for the first transactions before the end of its window.
	salesPage = "/v1/transactions?end=2023-01-01T00%3A00%3A00Z&page=1&per=10"
)

var (
	credentials = map[string]string{"apiKey": "example-key"}
	before      = &v1.ImportReadWindow{OccurredBefore: "2023-01-01T00:00:00Z"}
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

// api answers a path, with its query when a reply names one, and keeps what it was asked.
type api struct {
	replies map[string]reply
	calls   []string
}

func school() map[string]reply {
	return map[string]reply{
		"/v1/users":            {body: `{"users":[{"id":7,"name":"Owner","email":"owner@example.com"}],"meta":{"number_of_pages":1}}`},
		"/v1/users/7":          {body: `{"id":7,"name":"Owner","email":"owner@example.com"}`},
		"/v1/users/70":         {body: sampleUser},
		"/v1/transactions":     {body: sampleTransactions},
		"/v1/pricing_plans/90": {body: `{"pricing_plan":{"id":90,"name":"Monthly","course_id":55}}`},
		"/v1/courses/55":       {body: `{"course":{"id":55,"name":"Cake Pops 101"}}`},
	}
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "developers.teachable.com" ||
		req.Header.Get("apiKey") != "example-key" {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.URL.RequestURI())
	r, ok := s.replies[req.URL.Path]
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

// each runs a test against the adapter embedded and over gRPC, with a school of its own.
func each(t *testing.T, change func(map[string]reply), run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{replies: school()}
			if change != nil {
				change(s.replies)
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(teachable.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

func answering(path string, r reply) func(map[string]reply) {
	return func(replies map[string]reply) { replies[path] = r }
}

func without(path string) func(map[string]reply) {
	return func(replies map[string]reply) { delete(replies, path) }
}

func check(t *testing.T, executor integrations.Executor, account string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	mode := "backfill"
	if stream == "users" {
		mode = "all"
	}
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1, Id: "7", Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	require.NoError(t, err)
	return page
}

func TestAUserNamesTheSchool(t *testing.T) {
	two := `{"users":[{"id":7,"email":"first@example.com"},{"id":9,"email":"owner@example.com"}],"meta":{"number_of_pages":1}}`
	const users, transactions = "/v1/users?per=20", "/v1/transactions?per=1"
	for name, test := range map[string]struct {
		account string
		change  func(map[string]reply)
		want    string
		calls   []string
	}{
		"the first":   {"", nil, "7", []string{users, "/v1/users/7", transactions}},
		"the bound":   {"7", nil, "7", []string{"/v1/users/7", users, transactions}},
		"one gone":    {"8", nil, "", []string{"/v1/users/8"}},
		"none at all": {"", answering("/v1/users", reply{body: `{"users":[],"meta":{}}`}), "", []string{users}},
		"the owner": {"", func(replies map[string]reply) {
			replies["/v1/users"] = reply{body: two}
			replies["/v1/users/9"] = reply{body: `{"id":9,"role":"owner"}`}
		}, "9", []string{users, "/v1/users/7", "/v1/users/9", transactions}},
		"the owner the list shows": {"", answering("/v1/users", reply{body: jsontest.Edit(t, two, jsontest.Add("/users/1/role", "owner"))}),
			"9", []string{users, transactions}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.change, func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, test.account)
				access, issue := v1.CheckState_CHECK_STATE_AVAILABLE, v1.IssueKind_ISSUE_KIND_UNSPECIFIED
				if test.want == "" {
					access, issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
				}
				assert.Equal(t, test.want, report.GetAccountId())
				assert.Equal(t, access, report.GetAccess())
				assert.Equal(t, issue, report.GetIssue().GetKind())
				assert.Equal(t, test.calls, s.calls)
			})
		})
	}
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, want := range map[string]struct {
		reply reply
		issue v1.IssueKind
	}{
		"forbidden":   {reply{status: http.StatusForbidden}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"not found":   {reply{status: http.StatusNotFound}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"unreachable": {reply{failure: errors.New("example-key leaked")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/users", want.reply), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, "")
				assert.Equal(t, want.issue, report.GetIssue().GetKind())
				assert.NotContains(t, report.String(), "example-")
				assert.Equal(t, []string{"/v1/users?per=20"}, s.calls)
			})
		})
	}
}

func skipped(id string, reason v1.SkippedRecordReason) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: id, Reason: reason}}}
}

func TestUsersArePagedToTheEnd(t *testing.T) {
	people := []*v1.ImportOperation{
		{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: "70", Email: "student@example.com", FirstName: "John", LastName: "Van Doe",
		}}},
		skipped("71", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID),
	}
	for name, test := range map[string]struct {
		meta       object
		checkpoint string
		asked      string
		// next is empty after the last page.
		next string
	}{
		"the first page":              {object{"number_of_pages": 2}, "", "/v1/users?page=1&per=20", "p:2"},
		"the last page":               {object{"number_of_pages": 2}, "p:2", "/v1/users?page=2&per=20", ""},
		"past the last page":          {object{"number_of_pages": 2}, "p:500", "/v1/users?page=500&per=20", ""},
		"the last a number reaches":   {object{"number_of_pages": 600}, "p:500", "/v1/users?page=500&per=20", "a:71"},
		"a cursor":                    {object{"has_more_results": true}, "a:60", "/v1/users?per=20&search_after=60", "a:71"},
		"the last page past a cursor": {object{"has_more_results": false}, "a:60", "/v1/users?per=20&search_after=60", ""},
	} {
		t.Run(name, func(t *testing.T) {
			body := jsontest.Of(object{"users": list{
				object{"id": 70, "name": "John Van Doe", "email": "student@example.com"}, object{"id": 71, "name": nil, "email": ""},
			}, "meta": test.meta})
			each(t, answering("/v1/users", reply{body: body}), func(t *testing.T, executor integrations.Executor, s *api) {
				page := read(t, executor, "users", test.checkpoint, nil)
				assert.Nil(t, page.GetIssue())
				assert.Empty(t, cmp.Diff(people, page.GetOperations(), protocmp.Transform()))
				assert.Equal(t, test.next, string(page.GetCheckpoint()))
				assert.Equal(t, test.next == "", page.GetComplete())
				assert.Equal(t, []string{"/v1/users/7", test.asked}, s.calls)
			})
		})
	}
}

// sale is the sample transaction as the contract has it, after changes.
func sale(changes ...func(*v1.Order)) *v1.Order {
	order := &v1.Order{
		ExternalId: "12345", OccurredAt: "2022-05-27T19:04:00Z", UpdatedAt: "2022-05-27T19:04:00Z",
		Currency: "USD", Total: "2.20", Email: "student@example.com",
		Lines: []*v1.OrderLine{{ProductId: "55", VariantId: "90", Name: "Cake Pops 101", Quantity: "1", UnitPrice: "2.00"}},
	}
	for _, change := range changes {
		change(order)
	}
	return order
}

func imported(order *v1.Order) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
		Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
	}}
}

// assertSales reads the transactions, which are one page.
func assertSales(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, want ...*v1.ImportOperation) {
	t.Helper()
	page := read(t, executor, "transactions", "", window)
	assert.Empty(t, cmp.Diff(&v1.ReadImportPageResponse{Complete: true, Operations: want}, page, protocmp.Transform()))
}

func TestAPastTransaction(t *testing.T) {
	t.Run("before the end", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
			assertSales(t, executor, before, imported(sale()))
			assert.Contains(t, s.calls, salesPage)
		})
	})
	t.Run("at the end", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
			assertSales(t, executor, &v1.ImportReadWindow{OccurredBefore: "2022-05-27T19:04:00Z"})
		})
	})
	t.Run("no end", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, read(t, executor, "transactions", "", nil).GetIssue().GetKind())
			assert.Empty(t, s.calls)
		})
	})
}

func TestAPageReadsNothingTwice(t *testing.T) {
	row := func(id, user int, currency string) object {
		return object{
			"id": id, "user_id": user, "pricing_plan_id": 90, "created_at": "2022-05-27T19:04:00Z", "final_price": 200, "currency": currency, "status": "paid",
		}
	}
	three := jsontest.Edit(t, sampleTransactions,
		jsontest.Add("/transactions/0", row(12347, 71, "POINTS")), jsontest.Add("/transactions/0", row(12346, 70, "USD")))
	each(t, answering("/v1/transactions", reply{body: three}), func(t *testing.T, executor integrations.Executor, s *api) {
		untaxed := sale(func(order *v1.Order) { order.ExternalId, order.Total = "12346", "2.00" })
		assertSales(t, executor, before, imported(untaxed),
			skipped("12347", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE), imported(sale()))
		// The course is named by the buyer's record, and nothing is read of a transaction that does not fit.
		assert.Equal(t, []string{"/v1/users/7", salesPage, "/v1/users/70", "/v1/pricing_plans/90"}, s.calls)
	})
}

func TestWhichTransactionsWerePaid(t *testing.T) {
	set := func(name string, value any) jsontest.Change { return jsontest.Replace("/transactions/0/"+name, value) }
	in := func(currency, total, price string) *v1.ImportOperation {
		return imported(sale(func(order *v1.Order) {
			order.Currency, order.Total, order.Lines[0].UnitPrice = currency, total, price
		}))
	}
	refunded := func(at, total string) *v1.ImportOperation {
		return imported(sale(func(order *v1.Order) {
			order.UpdatedAt, order.Refunds = at, []*v1.OrderRefund{{ExternalId: "12345", OccurredAt: at, Total: total}}
		}))
	}
	const (
		invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
		unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	)
	for name, test := range map[string]struct {
		changes []jsontest.Change
		want    []*v1.ImportOperation
	}{
		"unpaid":          {[]jsontest.Change{set("status", nil)}, nil},
		"free":            {[]jsontest.Change{set("final_price", 0), set("tax_charge", 0)}, nil},
		"partly refunded": {[]jsontest.Change{set("amount_refunded", 50)}, []*v1.ImportOperation{refunded("2022-05-27T19:04:00Z", "0.50")}},
		"fully refunded": {[]jsontest.Change{set("amount_refunded", 220), set("refunded_at", "2022-06-01T00:00:00Z")},
			[]*v1.ImportOperation{refunded("2022-06-01T00:00:00Z", "2.20")}},
		"charged back":        {[]jsontest.Change{set("has_chargeback", true)}, []*v1.ImportOperation{imported(sale())}},
		"no decimals":         {[]jsontest.Change{set("currency", "JPY")}, []*v1.ImportOperation{in("JPY", "220", "200")}},
		"three decimals":      {[]jsontest.Change{set("currency", "KWD")}, []*v1.ImportOperation{in("KWD", "0.220", "0.200")}},
		"no currency":         {[]jsontest.Change{set("currency", "")}, []*v1.ImportOperation{skipped("12345", invalid)}},
		"not a currency":      {[]jsontest.Change{set("currency", "ZZZ")}, []*v1.ImportOperation{skipped("12345", unrepresentable)}},
		"not a currency code": {[]jsontest.Change{set("currency", "POINTS")}, []*v1.ImportOperation{skipped("12345", unrepresentable)}},
	} {
		t.Run(name, func(t *testing.T) {
			body := jsontest.Edit(t, sampleTransactions, test.changes...)
			each(t, answering("/v1/transactions", reply{body: body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				assertSales(t, executor, before, test.want...)
			})
		})
	}
}

func TestATransactionWhoseRecordsAreGone(t *testing.T) {
	unnamed := sale(func(order *v1.Order) {
		order.Lines = []*v1.OrderLine{{VariantId: "90", Quantity: "1", UnitPrice: "2.00"}}
	})
	for name, test := range map[string]struct {
		path string
		want *v1.ImportOperation
	}{
		"the plan": {"/v1/pricing_plans/90", imported(unnamed)},
		"the user": {"/v1/users/70", skipped("12345", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, without(test.path), func(t *testing.T, executor integrations.Executor, s *api) {
				assertSales(t, executor, before, test.want)
				assert.Contains(t, s.calls, test.path)
			})
		})
	}
}

func verify(t *testing.T, executor integrations.Executor, url, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: url, Body: []byte(body),
		Settings: map[string]string{"webhookToken": "a-long-webhook-token"},
	})
	require.NoError(t, err)
	return response
}

// completion is the sample enrollment's completion, after changes.
func completion(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	return jsontest.Edit(t, sampleEnrollment, append([]jsontest.Change{jsontest.Replace("/type", "Enrollment.completed")}, changes...)...)
}

func TestACallbackNamesTheRecordsAlone(t *testing.T) {
	for name, test := range map[string]struct {
		body               string
		kind, id, delivery string
		facts              string
	}{
		"a sale":        {sampleSale, "transaction", "12345", "transaction:12345:0", `{"t":"2022-05-27T19:04:47Z","u":70}`},
		"an enrollment": {sampleEnrollment, "enrollment", "55:70", "enrollment:4242:1653662825", `{"t":"2022-05-27T14:47:05Z"}`},
		"a completion":  {completion(t), "completion", "55:70", "completion:55:70:1653662825", `{"t":"2022-05-27T14:47:05Z"}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
				// A delivery sent again is the same one.
				for range 2 {
					response := verify(t, executor, address, test.body)
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
					references := response.GetBusinessEvents().GetNotificationReferences()
					require.Len(t, references, 1)
					assert.Equal(t, test.kind, references[0].GetKind())
					assert.Equal(t, test.id, references[0].GetId())
					assert.Equal(t, test.delivery, references[0].GetDeliveryId())
					assert.Nil(t, references[0].GetPerson())
					jsontest.Same(t, references[0].GetFacts(), test.facts)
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
		"no token":      {"https://example.com/hook", sampleSale, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another token": {"https://example.com/hook?token=other", sampleSale, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"an unsubscription": {address, `{"type":"User.unsubscribe_from_marketing_emails","object":{"id":1}}`,
			v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"a canceled subscription": {address, `{"type":"Sale.subscription_canceled","object":{"id":1}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"a test":                  {address, jsontest.Edit(t, sampleSale, jsontest.Replace("/0/livemode", false)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"no course":               {address, `{"type":"Enrollment.created","object":{"id":1,"user_id":2}}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"not JSON":                {address, `no`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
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
			Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1}, Method: http.MethodPost,
			Url: "https://example.com/hook", Body: []byte(sampleSale),
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
		assert.Nil(t, response.GetBusinessEvents())
	})
}

// resolve resolves the reference the adapter makes of a delivery.
func resolve(t *testing.T, executor integrations.Executor, delivery string) *v1.ResolveNotificationResponse {
	t.Helper()
	references := verify(t, executor, address, delivery).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1, Id: "7", Access: integrations.ByCredentials(credentials)},
		Reference: references[0],
	})
	require.NoError(t, err)
	return response
}

func TestATransactionWebhookIsTheOrderTheImportReads(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		items := resolve(t, executor, sampleSale).GetOperations().GetItems()
		require.Len(t, items, 1)
		assert.Empty(t, cmp.Diff(sale(), items[0].GetOrder(), protocmp.Transform()))
		assertSales(t, executor, before, imported(sale()))
	})
}

// now is the time of an event that the reads can still be behind.
func now() string { return time.Now().UTC().Format(time.RFC3339) }

func TestATransactionNotListedYet(t *testing.T) {
	empty := `{"transactions":[],"meta":{"number_of_pages":0}}`
	fresh := jsontest.Replace("/0/created", now())
	for name, test := range map[string]struct {
		listed, delivery string
		issue            v1.IssueKind
		ignored          v1.NotificationIgnoreReason
	}{
		"fresh": {listed: empty, delivery: jsontest.Edit(t, sampleSale, fresh), issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"old":   {listed: empty, delivery: sampleSale, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"a refund the list lacks": {
			listed: sampleTransactions, delivery: jsontest.Edit(t, sampleSale, fresh, jsontest.Replace("/0/type", "Transaction.refunded")),
			issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/transactions", reply{body: test.listed}), func(t *testing.T, executor integrations.Executor, s *api) {
				got := resolve(t, executor, test.delivery)
				assert.Equal(t, test.issue, got.GetIssue().GetKind())
				assert.Equal(t, test.ignored, got.GetIgnored())
				assert.Equal(t, []string{"/v1/users/7", "/v1/transactions?page=1&per=20&user_id=70"}, s.calls)
			})
		})
	}
}

func TestEnrollmentAndCompletion(t *testing.T) {
	for name, test := range map[string]struct{ delivery, action, id, at string }{
		"enrolled":  {sampleEnrollment, "Course Enrolled", "course_enrolled:55:70:1653662817", "2022-05-27T14:46:57Z"},
		"completed": {completion(t), "Course Completed", "course_completed:55:70", "2022-05-28T10:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
				items := resolve(t, executor, test.delivery).GetOperations().GetItems()
				require.Len(t, items, 2)
				for _, item := range items {
					assert.Equal(t, test.id, item.GetMessageId())
					assert.Equal(t, test.at, item.GetOccurredAt().AsTime().Format(time.RFC3339Nano))
					assert.Empty(t, item.GetUserId())
				}
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"student@example.com","name":"John Van Doe"}`)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"courseId":"55","courseName":"Cake Pops 101"}`)
			})
		})
	}
}

func TestAnEnrollmentThatIsNotReported(t *testing.T) {
	for name, test := range map[string]struct {
		change           jsontest.Change
		delivery, reason string
	}{
		"not enrolled":  {jsontest.Replace("/courses/0/is_active_enrollment", false), sampleEnrollment, "the user is not enrolled in the course"},
		"not completed": {jsontest.Replace("/courses/0/completed_at", nil), completion(t), "the course is not completed"},
		"no email":      {jsontest.Replace("/email", ""), sampleEnrollment, "the user has no email address"},
	} {
		t.Run(name, func(t *testing.T) {
			user := jsontest.Edit(t, sampleUser, test.change)
			each(t, answering("/v1/users/70", reply{body: user}), func(t *testing.T, executor integrations.Executor, _ *api) {
				items := resolve(t, executor, test.delivery).GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.Equal(t, test.reason, items[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestAnEnrollmentWhoseUserCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"gone":      {status: http.StatusNotFound, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"throttled": {status: http.StatusTooManyRequests, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/users/70", reply{status: test.status}), func(t *testing.T, executor integrations.Executor, s *api) {
				got := resolve(t, executor, sampleEnrollment)
				assert.Equal(t, test.ignored, got.GetIgnored())
				assert.Equal(t, test.issue, got.GetIssue().GetKind())
				assert.Equal(t, []string{"/v1/users/7", "/v1/users/70"}, s.calls)
			})
		})
	}
}

func TestAnotherSchoolIsNotRead(t *testing.T) {
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) *v1.Issue{
		"notification": func(t *testing.T, executor integrations.Executor) *v1.Issue {
			return resolve(t, executor, sampleEnrollment).GetIssue()
		},
		"import": func(t *testing.T, executor integrations.Executor) *v1.Issue {
			return read(t, executor, "users", "", &v1.ImportReadWindow{}).GetIssue()
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, without("/v1/users/7"), func(t *testing.T, executor integrations.Executor, s *api) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, issue(t, executor).GetKind())
				assert.Equal(t, []string{"/v1/users/7"}, s.calls)
			})
		})
	}
}

func TestWhatIsNotShownYetIsReadAgain(t *testing.T) {
	completed := completion(t, jsontest.Replace("/created", now()))
	for name, user := range map[string]reply{
		"not completed": {body: jsontest.Edit(t, sampleUser, jsontest.Replace("/courses/0/completed_at", nil))},
		"no course":     {body: `{"id":70,"email":"student@example.com","courses":[]}`},
		"no user":       {status: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/users/70", user), func(t *testing.T, executor integrations.Executor, s *api) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, resolve(t, executor, completed).GetIssue().GetKind())
				assert.Equal(t, []string{"/v1/users/7", "/v1/users/70"}, s.calls)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(teachable.New(&http.Client{Transport: &api{replies: school()}})))
	integrationstest.SettingsVersions(t, registry, teachable.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, "7", report.GetAccountId())
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body     string
		want     v1.IssueKind
		complete bool
	}{
		"missing": {`{"meta":{"number_of_pages":0}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
		"empty":   {`{"users":[],"transactions":[],"meta":{"number_of_pages":0}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
	} {
		for stream, window := range map[string]*v1.ImportReadWindow{"users": nil, "transactions": before} {
			t.Run(name+" "+stream, func(t *testing.T) {
				each(t, answering("/v1/"+stream, reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
					page := read(t, executor, stream, "", window)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.Equal(t, test.complete, page.GetComplete())
				})
			})
		}
	}
}
