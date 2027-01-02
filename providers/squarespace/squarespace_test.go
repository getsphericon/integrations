package squarespace_test

import (
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/squarespace"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

var (
	//go:embed testdata/contacts.json
	sampleContacts string
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/transactions.json
	sampleTransactions string
)

const (
	siteID  = "5863f6faf7e0abc3cf95ce3a"
	orderID = "585d498fdee9f31a60284a37"

	websitePath      = "/1.0/authorization/website"
	contactsPath     = "/v1/contacts"
	ordersPath       = "/1.0/commerce/orders"
	transactionsPath = "/1.0/commerce/transactions"
)

var credentials = map[string]string{"apiKey": "example-key"}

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

// api answers by path, and keeps what it was asked.
type api struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []url.Values
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "api.squarespace.com" ||
		req.Header.Get("Authorization") != "Bearer example-key" || req.Header.Get("User-Agent") == "" {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.URL.Path)
	s.queries = append(s.queries, req.URL.Query())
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

// site holds one order and the transactions.
func site(order, transactions string) func(*http.Request) reply {
	answers := map[string]string{
		websitePath:      jsontest.Of(object{"id": siteID, "url": "https://example.com"}),
		contactsPath:     sampleContacts,
		ordersPath:       jsontest.Of(object{"result": list{json.RawMessage(order)}, "pagination": object{"hasNextPage": false}}),
		transactionsPath: transactions,
	}
	return func(req *http.Request) reply {
		if answer, ok := answers[req.URL.Path]; ok {
			return reply{body: answer}
		}
		return reply{status: 404}
	}
}

func plain() func(*http.Request) reply { return site(sampleOrder, sampleTransactions) }

// each runs a test against the adapter embedded and over gRPC, with a site of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(squarespace.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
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
	require.NoError(t, err)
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
	t.Run("the key's own", func(t *testing.T) {
		each(t, plain(), func(t *testing.T, executor integrations.Executor, _ *api) {
			report := check(t, executor)
			assert.Equal(t, siteID, report.GetAccountId())
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Len(t, report.GetImportStreams(), 2)
		})
	})
	for _, stream := range []string{"contacts", "orders"} {
		t.Run("another, for "+stream, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if req.URL.Path == websitePath {
					return reply{body: `{"id":"another"}`}
				}
				return reply{status: 500}
			}, func(t *testing.T, executor integrations.Executor, s *api) {
				got := read(t, executor, stream, "", window(stream))
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetIssue().GetKind())
				assert.Equal(t, []string{websitePath}, s.calls)
			})
		})
	}
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	answer := plain()
	each(t, func(req *http.Request) reply {
		if req.URL.Path == transactionsPath {
			return reply{status: 403}
		}
		return answer(req)
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		streams := report.GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "contacts", streams[0].GetId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, streams[0].GetAvailability())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[1].GetIssue().GetKind())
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
				report := check(t, executor)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				for _, stream := range []string{"contacts", "orders"} {
					got := read(t, executor, stream, "", window(stream))
					assert.Equal(t, test.want, got.GetIssue().GetKind(), stream)
					assert.False(t, got.GetComplete(), stream)
					assert.Empty(t, got.GetOperations(), stream)
				}
				assert.Equal(t, []string{websitePath, websitePath, websitePath}, s.calls)
			})
		})
	}
}

func TestContactsAndTheirConsent(t *testing.T) {
	const (
		subscribed   = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED
		unsubscribed = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED
	)
	each(t, plain(), func(t *testing.T, executor integrations.Executor, _ *api) {
		got := read(t, executor, "contacts", "", nil)
		assert.True(t, got.GetComplete())
		operations := got.GetOperations()
		require.Len(t, operations, 4)
		joined, left := operations[0].GetCustomer(), operations[1].GetCustomer()
		never, gone := operations[2].GetCustomer(), operations[3].GetCustomer()
		assert.Equal(t, "jane@example.com", joined.GetEmail())
		assert.Equal(t, "en-US", joined.GetLocale())
		assert.Equal(t, "Jane", joined.GetFirstName())
		assert.Equal(t, subscribed, joined.GetEmailSubscription().GetState())
		assert.Equal(t, "2024-08-25T15:00:00Z", joined.GetEmailSubscription().GetRecordedAt().AsTime().Format(time.RFC3339))
		assert.Equal(t, "left@example.com", left.GetEmail())
		assert.Equal(t, unsubscribed, left.GetEmailSubscription().GetState())
		assert.Equal(t, "2024-09-01T09:00:00Z", left.GetEmailSubscription().GetRecordedAt().AsTime().Format(time.RFC3339))
		assert.Equal(t, "buyer@example.com", never.GetEmail())
		assert.Nil(t, never.GetEmailSubscription())
		assert.Equal(t, "gone@example.com", gone.GetEmail())
		assert.Equal(t, unsubscribed, gone.GetEmailSubscription().GetState())
		assert.Nil(t, gone.GetEmailSubscription().GetRecordedAt())
	})
}

func TestPagesToTheEnd(t *testing.T) {
	for stream, test := range map[string]struct {
		path, key   string
		window      *v1.ImportReadWindow
		first, next url.Values
	}{
		"contacts": {contactsPath, "contacts", nil, url.Values{"pageSize": {"200"}}, url.Values{"pageSize": {"200"}, "cursor": {"abc"}}},
		// A cursor of orders goes alone.
		"orders": {ordersPath, "result", changes, url.Values{
			"modifiedAfter": {"2026-12-01T09:59:59.500Z"}, "modifiedBefore": {"2026-12-01T11:00:01.000Z"},
			"paymentStates": {"PAID,REFUNDED,PARTIALLY_PAID,REFUND_PENDING,REFUND_FAILED"},
		}, url.Values{"cursor": {"abc"}}},
	} {
		t.Run(stream, func(t *testing.T) {
			answer := plain()
			first := jsontest.Of(object{test.key: list{}, "pagination": object{"hasNextPage": true, "nextPageCursor": "abc"}})
			last := jsontest.Of(object{test.key: list{}, "pagination": object{"hasNextPage": false}})
			each(t, func(req *http.Request) reply {
				switch {
				case req.URL.Path != test.path:
					return answer(req)
				case req.URL.Query().Get("cursor") == "":
					return reply{body: first}
				default:
					return reply{body: last}
				}
			}, func(t *testing.T, executor integrations.Executor, s *api) {
				one := read(t, executor, stream, "", test.window)
				assert.False(t, one.GetComplete())
				require.Equal(t, "abc", string(one.GetCheckpoint()))
				two := read(t, executor, stream, "abc", test.window)
				assert.Nil(t, two.GetIssue())
				assert.True(t, two.GetComplete())
				require.Equal(t, []string{websitePath, test.path, websitePath, test.path}, s.calls)
				assert.Equal(t, test.first, s.queries[1])
				assert.Equal(t, test.next, s.queries[3])
			})
		})
	}
}

func orderOf(t *testing.T, got *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	require.Nil(t, got.GetIssue())
	require.Len(t, got.GetOperations(), 1)
	order := got.GetOperations()[0].GetEvent().GetOrder()
	require.NotNil(t, order)
	return order
}

func TestAPastOrder(t *testing.T) {
	each(t, plain(), func(t *testing.T, executor integrations.Executor, s *api) {
		want := &v1.Order{
			ExternalId: orderID, OccurredAt: "2026-03-03T15:58:07.187Z", UpdatedAt: "2026-03-04T10:00:00Z",
			Currency: "USD", Total: "49.00", Email: "jane@example.com",
			Lines: []*v1.OrderLine{{
				ProductId: "565c8f3da7c8a3cf71d5fd0a", VariantId: "88c16ee4-547b-445e-a392-bded9991ae30", Name: "Journal",
				Sku: "SQ3381024", Quantity: "2", UnitPrice: "24.50",
			}},
		}
		assert.Empty(t, cmp.Diff(want, orderOf(t, read(t, executor, "orders", "", past)), protocmp.Transform()))
		// An order without refunds asks for none.
		assert.Equal(t, []string{websitePath, ordersPath}, s.calls)
	})
}

// order is the order of testdata after changes.
func order(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	if len(changes) == 0 {
		return sampleOrder
	}
	return jsontest.Edit(t, sampleOrder, changes...)
}

func TestRefunds(t *testing.T) {
	someRefunded := order(t, jsontest.Replace("/refundedTotal/value", "10.00"))
	t.Run("settled", func(t *testing.T) {
		each(t, site(someRefunded, sampleTransactions), func(t *testing.T, executor integrations.Executor, s *api) {
			order := orderOf(t, read(t, executor, "orders", "", past))
			assert.Empty(t, cmp.Diff([]*v1.OrderRefund{
				{ExternalId: "cfdb6b87-64bf-461a-b48b-eca7bd2389fc", OccurredAt: "2026-03-04T10:00:00Z", Total: "10.00"},
			}, order.GetRefunds(), protocmp.Transform()))
			require.Equal(t, []string{websitePath, ordersPath, transactionsPath}, s.calls)
			assert.Equal(t, url.Values{"orderId": {orderID}}, s.queries[2])
		})
	})
	for _, state := range []string{"REFUND_PENDING", "REFUND_FAILED"} {
		t.Run(state, func(t *testing.T) {
			unsettled := jsontest.Edit(t, someRefunded, jsontest.Replace("/paymentState", state))
			each(t, site(unsettled, sampleTransactions), func(t *testing.T, executor integrations.Executor, s *api) {
				assert.Empty(t, orderOf(t, read(t, executor, "orders", "", past)).GetRefunds())
				assert.Equal(t, []string{websitePath, ordersPath}, s.calls)
			})
		})
	}
	t.Run("of another order", func(t *testing.T) {
		other := jsontest.Edit(t, sampleTransactions, jsontest.Replace("/documents/0/salesOrderId", "other"))
		each(t, site(someRefunded, other), func(t *testing.T, executor integrations.Executor, s *api) {
			_, err := page(t, executor, "orders", "", past)
			// The executor keeps the adapter's own error to itself, so the calls show what it gave up on.
			require.ErrorContains(t, err, "failed")
			assert.NotContains(t, err.Error(), "jane@")
			assert.Equal(t, []string{websitePath, ordersPath, transactionsPath}, s.calls)
		})
	})
}

func TestWhichOrdersAreReported(t *testing.T) {
	payment := func(state string) []jsontest.Change {
		return []jsontest.Change{jsontest.Replace("/paymentState", state)}
	}
	for name, test := range map[string]struct {
		changes  []jsontest.Change
		reported bool
		canceled string
	}{
		"paid":                    {nil, true, ""},
		"partly paid":             {payment("PARTIALLY_PAID"), true, ""},
		"refunded":                {payment("REFUNDED"), true, ""},
		"refund failed":           {payment("REFUND_FAILED"), true, ""},
		"refund pending":          {payment("REFUND_PENDING"), true, ""},
		"cancelled after payment": {[]jsontest.Change{jsontest.Replace("/fulfillmentStatus", "CANCELED")}, true, "2026-03-04T10:00:00Z"},
		"not charged":             {payment("NOT_CHARGED"), false, ""},
		"authorized":              {payment("AUTHORIZED"), false, ""},
		"pending":                 {payment("PENDING"), false, ""},
		"failed":                  {payment("FAILED"), false, ""},
		"test order":              {[]jsontest.Change{jsontest.Replace("/testmode", true)}, false, ""},
		"free":                    {[]jsontest.Change{jsontest.Replace("/grandTotal/value", "0.00")}, false, ""},
		"nobody named":            {[]jsontest.Change{jsontest.Remove("/customerEmail")}, false, ""},
		"placed after the start":  {[]jsontest.Change{jsontest.Replace("/createdOn", "2027-03-03T15:58:07.187Z")}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, site(order(t, test.changes...), sampleTransactions), func(t *testing.T, executor integrations.Executor, _ *api) {
				got := read(t, executor, "orders", "", past)
				assert.Nil(t, got.GetIssue())
				assert.True(t, got.GetComplete())
				if !test.reported {
					assert.Empty(t, got.GetOperations())
					return
				}
				assert.Equal(t, test.canceled, orderOf(t, got).GetCancelledAt())
			})
		})
	}
}

func TestAnOrderThatCannotBeRecordedIsNamed(t *testing.T) {
	each(t, site(order(t, jsontest.Remove("/modifiedOn")), sampleTransactions), func(t *testing.T, executor integrations.Executor, _ *api) {
		operations := read(t, executor, "orders", "", past).GetOperations()
		require.Len(t, operations, 1)
		assert.Equal(t, orderID, operations[0].GetSkipped().GetExternalId())
		assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID, operations[0].GetSkipped().GetReason())
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(squarespace.New(&http.Client{Transport: &api{answer: plain()}})))
	integrationstest.SettingsVersions(t, registry, squarespace.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: squarespace.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, siteID, report.GetAccountId())
		})
}

// The list may be left out when it is empty, so the pagination tells a page from another answer.
func TestAPageWithoutItsPaginationIsNoEnd(t *testing.T) {
	website := jsontest.Of(object{"id": siteID})
	for name, test := range map[string]struct {
		body     string
		want     v1.IssueKind
		complete bool
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
		"empty":   {`{"contacts":[],"result":[],"pagination":{"hasNextPage":false}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
	} {
		for _, stream := range []string{"contacts", "orders"} {
			t.Run(name+", "+stream, func(t *testing.T) {
				each(t, func(req *http.Request) reply {
					if req.URL.Path == websitePath {
						return reply{body: website}
					}
					return reply{body: test.body}
				}, func(t *testing.T, executor integrations.Executor, _ *api) {
					got := read(t, executor, stream, "", window(stream))
					assert.Equal(t, test.want, got.GetIssue().GetKind())
					assert.Equal(t, test.complete, got.GetComplete())
					assert.Empty(t, got.GetOperations())
				})
			})
		}
	}
}
