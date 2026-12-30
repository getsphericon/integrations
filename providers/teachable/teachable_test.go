package teachable_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/teachable"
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

const address = "https://example.com/hook?token=a-long-webhook-token"

var credentials = map[string]string{"apiKey": "example-key"}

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
			if err := registry.Register(teachable.New(&http.Client{Transport: s})); err != nil {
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

func answering(path string, r reply) func(map[string]reply) {
	return func(replies map[string]reply) { replies[path] = r }
}

func check(t *testing.T, executor integrations.Executor, account string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestTheFirstUserNamesTheSchool(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, ""); report.GetAccountId() != "7" || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("report = %v", report)
		}
		if report := check(t, executor, "7"); report.GetAccountId() != "7" {
			t.Errorf("bound = %v", report)
		}
		if report := check(t, executor, "8"); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Errorf("the user is gone = %v", report)
		}
	})
	each(t, answering("/v1/users", reply{body: `{"users":[],"meta":{}}`}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, ""); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Errorf("empty school = %v", report)
		}
	})
}

func TestTheOwnerNamesTheSchool(t *testing.T) {
	two := `{"users":[{"id":7,"email":"first@example.com"},{"id":9,"email":"owner@example.com"}],"meta":{"number_of_pages":1}}`
	each(t, func(replies map[string]reply) {
		replies["/v1/users"] = reply{body: two}
		replies["/v1/users/9"] = reply{body: `{"id":9,"role":"owner"}`}
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		if report := check(t, executor, ""); report.GetAccountId() != "9" {
			t.Errorf("report = %v", report)
		}
	})
	shown := strings.Replace(two, `"id":9,`, `"id":9,"role":"owner",`, 1)
	each(t, answering("/v1/users", reply{body: shown}), func(t *testing.T, executor integrations.Executor, s *api) {
		if report := check(t, executor, ""); report.GetAccountId() != "9" || len(s.calls) != 2 {
			t.Errorf("report = %v after %v", report, s.calls)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, want := range map[string]struct {
		reply reply
		issue v1.IssueKind
	}{
		"forbidden":   {reply{status: 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"not found":   {reply{status: 404}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"unreachable": {reply{failure: errors.New("example-key leaked")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/users", want.reply), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, "")
				if report.GetIssue().GetKind() != want.issue || strings.Contains(report.String(), "example-") || len(s.calls) != 1 {
					t.Errorf("report = %v after %v", report, s.calls)
				}
			})
		})
	}
}

func TestUsersArePagedToTheEnd(t *testing.T) {
	people := func(meta string) func(map[string]reply) {
		return answering("/v1/users", reply{body: `{"users":[{"id":70,"name":"John Van Doe","email":"student@example.com"},{"id":71,"name":null,"email":""}],"meta":` + meta + `}`})
	}
	each(t, people(`{"number_of_pages":2}`), func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "users", "", nil)
		if page.GetComplete() || string(page.GetCheckpoint()) != "p:2" || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetFirstName() != "John" || person.GetLastName() != "Van Doe" || person.GetEmailSubscription() != nil ||
			page.GetOperations()[1].GetSkipped().GetExternalId() != "71" {
			t.Errorf("page = %v", page)
		}
		if page := read(t, executor, "users", "p:2", nil); !page.GetComplete() || len(page.GetCheckpoint()) != 0 {
			t.Errorf("last page = %v", page)
		}
		// The last page a number reaches gives a cursor.
		if page := read(t, executor, "users", "p:500", nil); !page.GetComplete() {
			t.Errorf("page = %v", page)
		}
	})
	each(t, people(`{"number_of_pages":600}`), func(t *testing.T, executor integrations.Executor, _ *api) {
		if page := read(t, executor, "users", "p:500", nil); string(page.GetCheckpoint()) != "a:71" {
			t.Errorf("page = %v", page)
		}
	})
	each(t, people(`{"has_more_results":true}`), func(t *testing.T, executor integrations.Executor, s *api) {
		if page := read(t, executor, "users", "a:60", nil); string(page.GetCheckpoint()) != "a:71" || page.GetComplete() {
			t.Errorf("page = %v", page)
		}
		if !slices.Contains(s.calls, "/v1/users?per=20&search_after=60") {
			t.Errorf("calls = %v", s.calls)
		}
	})
	each(t, people(`{"has_more_results":false}`), func(t *testing.T, executor integrations.Executor, _ *api) {
		if page := read(t, executor, "users", "a:60", nil); !page.GetComplete() {
			t.Errorf("page = %v", page)
		}
	})
}

func row(changes ...string) reply {
	return reply{body: strings.NewReplacer(changes...).Replace(sampleTransactions)}
}

var before = &v1.ImportReadWindow{OccurredBefore: "2023-01-01T00:00:00Z"}

func TestAPastTransaction(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "transactions", "", before)
		order := page.GetOperations()[0].GetEvent().GetOrder()
		line := order.GetLines()[0]
		if !page.GetComplete() || order.GetExternalId() != "12345" || order.GetTotal() != "2.20" || order.GetCurrency() != "USD" ||
			order.GetEmail() != "student@example.com" || order.GetOccurredAt() != "2022-05-27T19:04:00Z" ||
			line.GetName() != "Cake Pops 101" || line.GetProductId() != "55" || line.GetVariantId() != "90" || line.GetUnitPrice() != "2.00" ||
			len(order.GetRefunds()) != 0 {
			t.Errorf("order = %v", order)
		}
		if !slices.Contains(s.calls, "/v1/transactions?end=2023-01-01T00%3A00%3A00Z&page=1&per=10") {
			t.Errorf("calls = %v", s.calls)
		}
		if page := read(t, executor, "transactions", "", &v1.ImportReadWindow{OccurredBefore: "2022-05-27T19:04:00Z"}); len(page.GetOperations()) != 0 {
			t.Errorf("the end is exclusive: %v", page)
		}
		if page := read(t, executor, "transactions", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("unbounded = %v", page)
		}
	})
}

func TestAPageReadsNothingTwice(t *testing.T) {
	two := strings.Replace(sampleTransactions, `{"transactions": [`, `{"transactions": [
  {"id": 12346, "user_id": 70, "pricing_plan_id": 90, "created_at": "2022-05-27T19:04:00Z", "final_price": 200, "currency": "USD", "status": "paid"},
  {"id": 12347, "user_id": 71, "pricing_plan_id": 90, "created_at": "2022-05-27T19:04:00Z", "final_price": 200, "currency": "POINTS", "status": "paid"},`, 1)
	each(t, answering("/v1/transactions", reply{body: two}), func(t *testing.T, executor integrations.Executor, s *api) {
		if page := read(t, executor, "transactions", "", before); len(page.GetOperations()) != 3 {
			t.Fatalf("page = %v", page)
		}
		// The course is named by the buyer's record, and nothing is read of a transaction that does not fit.
		want := []string{"/v1/users/7", "/v1/transactions?end=2023-01-01T00%3A00%3A00Z&page=1&per=10", "/v1/users/70", "/v1/pricing_plans/90"}
		if !slices.Equal(s.calls, want) {
			t.Errorf("calls = %v", s.calls)
		}
	})
}

func TestWhichTransactionsWerePaid(t *testing.T) {
	for name, test := range map[string]struct {
		change  []string
		orders  int
		total   string
		refund  string
		skipped v1.SkippedRecordReason
	}{
		"unpaid":              {change: []string{`"paid"`, `null`}},
		"free":                {change: []string{`"final_price": 200`, `"final_price": 0`, `"tax_charge": 20`, `"tax_charge": 0`}},
		"partly refunded":     {change: []string{`"amount_refunded": 0`, `"amount_refunded": 50`}, orders: 1, total: "2.20", refund: "0.50"},
		"fully refunded":      {change: []string{`"amount_refunded": 0`, `"amount_refunded": 220`, `"refunded_at": null`, `"refunded_at": "2022-06-01T00:00:00Z"`}, orders: 1, total: "2.20", refund: "2.20"},
		"charged back":        {change: []string{`"has_chargeback": false`, `"has_chargeback": true`}, orders: 1, total: "2.20"},
		"no decimals":         {change: []string{`"USD"`, `"JPY"`}, orders: 1, total: "220"},
		"three decimals":      {change: []string{`"USD"`, `"KWD"`}, orders: 1, total: "0.220"},
		"no currency":         {change: []string{`"USD"`, `""`}, skipped: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
		"not a currency":      {change: []string{`"USD"`, `"ZZZ"`}, skipped: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE},
		"not a currency code": {change: []string{`"USD"`, `"POINTS"`}, skipped: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering("/v1/transactions", row(test.change...)), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "transactions", "", before)
				if test.skipped != 0 {
					if page.GetOperations()[0].GetSkipped().GetReason() != test.skipped {
						t.Errorf("page = %v", page)
					}
					return
				}
				if len(page.GetOperations()) != test.orders {
					t.Fatalf("page = %v", page)
				}
				if test.orders == 0 {
					return
				}
				order := page.GetOperations()[0].GetEvent().GetOrder()
				var refunded string
				if refunds := order.GetRefunds(); len(refunds) == 1 {
					refunded = refunds[0].GetTotal()
				}
				if order.GetTotal() != test.total || refunded != test.refund {
					t.Errorf("order = %v", order)
				}
			})
		})
	}
}

func TestAPlanThatIsGone(t *testing.T) {
	each(t, func(replies map[string]reply) { delete(replies, "/v1/pricing_plans/90") },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			line := read(t, executor, "transactions", "", before).GetOperations()[0].GetEvent().GetOrder().GetLines()[0]
			if line.GetVariantId() != "90" || line.GetName() != "" {
				t.Errorf("line = %v", line)
			}
		})
	each(t, func(replies map[string]reply) { delete(replies, "/v1/users/70") },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			page := read(t, executor, "transactions", "", before)
			if page.GetOperations()[0].GetSkipped().GetExternalId() != "12345" {
				t.Errorf("page = %v", page)
			}
		})
}

func verify(t *testing.T, executor integrations.Executor, url, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: url, Body: []byte(body),
		Settings: map[string]string{"webhookToken": "a-long-webhook-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestACallbackNamesTheRecordsAlone(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		for body, want := range map[string]string{
			sampleSale:       "transaction 12345 transaction:12345:0",
			sampleEnrollment: "enrollment 55:70 enrollment:4242:1653662825",
			strings.Replace(sampleEnrollment, "Enrollment.created", "Enrollment.completed", 1): "completion 55:70 completion:55:70:1653662825",
		} {
			for range 2 {
				references := verify(t, executor, address, body).GetBusinessEvents().GetNotificationReferences()
				if len(references) != 1 || fmt.Sprint(references[0].GetKind(), " ", references[0].GetId(), " ", references[0].GetDeliveryId()) != want ||
					references[0].GetPerson() != nil || strings.Contains(string(references[0].GetFacts()), "example.com") {
					t.Errorf("%s: references = %v", want, references)
				}
			}
		}
		for _, forged := range []string{"https://example.com/hook", "https://example.com/hook?token=other"} {
			if got := verify(t, executor, forged, sampleSale).GetOutcome(); got != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Errorf("%s = %v", forged, got)
			}
		}
		for body, want := range map[string]v1.CallbackOutcome{
			`{"type":"User.unsubscribe_from_marketing_emails","object":{"id":1}}`:   v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
			`{"type":"Sale.subscription_canceled","object":{"id":1}}`:               v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
			strings.Replace(sampleSale, `"livemode": true`, `"livemode": false`, 1): v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED,
			`{"type":"Enrollment.created","object":{"id":1,"user_id":2}}`:           v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
			`no`: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED,
		} {
			if got := verify(t, executor, address, body).GetOutcome(); got != want {
				t.Errorf("%s = %v", body, got)
			}
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: 1, Id: "7", Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// named is the reference the adapter makes of a delivery.
func named(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	return verify(t, executor, address, body).GetBusinessEvents().GetNotificationReferences()[0]
}

func reason(response *v1.ResolveNotificationResponse) string {
	items := response.GetOperations().GetItems()
	if len(items) != 1 {
		return ""
	}
	return items[0].GetIgnore().GetReason()
}

func TestATransactionWebhookIsTheOrderTheImportReads(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		order := resolve(t, executor, named(t, executor, sampleSale)).GetOperations().GetItems()[0].GetOrder()
		imported := read(t, executor, "transactions", "", before).GetOperations()[0].GetEvent().GetOrder()
		if order.GetExternalId() != imported.GetExternalId() || order.GetTotal() != "2.20" || order.GetEmail() != "student@example.com" {
			t.Errorf("order = %v, imported %v", order, imported)
		}
	})
}

func TestATransactionNotListedYet(t *testing.T) {
	empty := answering("/v1/transactions", reply{body: `{"transactions":[],"meta":{"number_of_pages":0}}`})
	each(t, empty, func(t *testing.T, executor integrations.Executor, _ *api) {
		fresh := strings.Replace(sampleSale, "2022-05-27T19:04:47+00:00", time.Now().UTC().Format(time.RFC3339), 1)
		if got := resolve(t, executor, named(t, executor, fresh)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			t.Errorf("fresh = %v", got)
		}
		if got := resolve(t, executor, named(t, executor, sampleSale)); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("old = %v", got)
		}
	})
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		refunded := strings.NewReplacer("Transaction.created", "Transaction.refunded",
			"2022-05-27T19:04:47+00:00", time.Now().UTC().Format(time.RFC3339)).Replace(sampleSale)
		if got := resolve(t, executor, named(t, executor, refunded)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			t.Errorf("a refund the list lacks = %v", got)
		}
	})
}

func TestEnrollmentAndCompletion(t *testing.T) {
	completed := strings.Replace(sampleEnrollment, "Enrollment.created", "Enrollment.completed", 1)
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *api) {
		for body, want := range map[string]struct{ action, id, at string }{
			sampleEnrollment: {"Course Enrolled", "course_enrolled:55:70:1653662817", "2022-05-27T14:46:57Z"},
			completed:        {"Course Completed", "course_completed:55:70", "2022-05-28T10:00:00Z"},
		} {
			items := resolve(t, executor, named(t, executor, body)).GetOperations().GetItems()
			var traits struct{ Email string }
			var properties map[string]any
			if len(items) != 2 || json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits) != nil ||
				json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties) != nil {
				t.Fatalf("items = %v", items)
			}
			track := items[1]
			if traits.Email != "student@example.com" || track.GetUserId() != "" || track.GetTrack().GetAction() != want.action ||
				track.GetMessageId() != want.id || track.GetOccurredAt().AsTime().Format(time.RFC3339) != want.at ||
				properties["courseName"] != "Cake Pops 101" {
				t.Errorf("%v %v", track, properties)
			}
		}
	})
	for change, test := range map[[2]string]struct{ body, reason string }{
		{`"is_active_enrollment": true`, `"is_active_enrollment": false`}: {sampleEnrollment, "the user is not enrolled in the course"},
		{`"2022-05-28T10:00:00Z"`, `null`}:                                {completed, "the course is not completed"},
		{`"student@example.com"`, `""`}:                                   {sampleEnrollment, "the user has no email address"},
	} {
		user := strings.Replace(sampleUser, change[0], change[1], 1)
		each(t, answering("/v1/users/70", reply{body: user}), func(t *testing.T, executor integrations.Executor, _ *api) {
			if got := reason(resolve(t, executor, named(t, executor, test.body))); got != test.reason {
				t.Errorf("reason = %q, want %q", got, test.reason)
			}
		})
	}
	each(t, func(replies map[string]reply) { delete(replies, "/v1/users/70") },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			got := resolve(t, executor, named(t, executor, sampleEnrollment))
			if got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
				t.Errorf("response = %v", got)
			}
		})
	each(t, answering("/v1/users/70", reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, named(t, executor, sampleEnrollment)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Errorf("response = %v", got)
		}
	})
	each(t, func(replies map[string]reply) { delete(replies, "/v1/users/7") },
		func(t *testing.T, executor integrations.Executor, _ *api) {
			got := resolve(t, executor, named(t, executor, sampleEnrollment))
			if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("another school = %v", got)
			}
			if page := read(t, executor, "users", "", &v1.ImportReadWindow{}); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("another school = %v", page)
			}
		})
}

func TestWhatIsNotShownYetIsReadAgain(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	completed := strings.NewReplacer("Enrollment.created", "Enrollment.completed", "2022-05-27T14:47:05+00:00", now).Replace(sampleEnrollment)
	for name, user := range map[string]string{
		"not completed": strings.Replace(sampleUser, `"2022-05-28T10:00:00Z"`, `null`, 1),
		"no course":     `{"id":70,"email":"student@example.com","courses":[]}`,
		"no user":       "",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(replies map[string]reply) {
				replies["/v1/users/70"] = reply{body: user}
				if user == "" {
					delete(replies, "/v1/users/70")
				}
			}, func(t *testing.T, executor integrations.Executor, _ *api) {
				if got := resolve(t, executor, named(t, executor, completed)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
					t.Errorf("response = %v", got)
				}
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(teachable.New(&http.Client{Transport: &api{replies: school()}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, teachable.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: teachable.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != "7" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{"meta":{"number_of_pages":0}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"users":[],"transactions":[],"meta":{"number_of_pages":0}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			change := func(replies map[string]reply) {
				replies["/v1/users"], replies["/v1/transactions"] = reply{body: test.body}, reply{body: test.body}
			}
			each(t, change, func(t *testing.T, executor integrations.Executor, _ *api) {
				for stream, window := range map[string]*v1.ImportReadWindow{"users": nil, "transactions": {OccurredBefore: "2026-12-01T00:00:00Z"}} {
					page := read(t, executor, stream, "", window)
					if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
						t.Errorf("%s = %v", stream, page)
					}
				}
			})
		})
	}
}
