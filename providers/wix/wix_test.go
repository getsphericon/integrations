package wix_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/wix"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/contacts.json
	sampleContacts string
)

const (
	siteID    = "11111111-2222-3333-4444-555555555555"
	otherSite = "99999999-2222-3333-4444-555555555555"
	orderID   = "0a000000-0000-4000-8000-000000000001"
	eventID   = "0f000000-0000-4000-8000-000000000009"

	noOrders   = `{"orders":[],"metadata":{"hasNext":false}}`
	noContacts = `{"contacts":[],"pagingMetadata":{"hasNext":false}}`
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

var credentials = map[string]string{"apiKey": "example-key", "siteId": siteID}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers Wix's paths for the site and keeps what it was asked.
type api struct {
	site   string
	answer func(path, body string) reply
	calls  []string
	bodies []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "www.wixapis.com" ||
		req.Header.Get("Authorization") != "example-key" || req.Header.Get("wix-site-id") != s.site {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.Path)
	s.bodies = append(s.bodies, string(body))
	r := s.answer(req.URL.Path, string(body))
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

// cursor is the cursor a request for contacts or orders names.
func cursor(body string) string {
	type query struct{ CursorPaging struct{ Cursor string } }
	var asked struct{ Query, Search query }
	_ = json.Unmarshal([]byte(body), &asked)
	return asked.Query.CursorPaging.Cursor + asked.Search.CursorPaging.Cursor
}

func fixed(r reply) func(string, string) reply { return func(string, string) reply { return r } }

// each runs a test against the adapter embedded and over gRPC, with a site of its own.
func each(t *testing.T, answer func(path, body string) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{site: siteID, answer: answer}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(wix.New(&http.Client{Transport: s})))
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
		Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func readAs(t *testing.T, executor integrations.Executor, account, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	mode := "backfill"
	if stream == "contacts" {
		mode = "all"
	}
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	require.NoError(t, err)
	return page
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	return readAs(t, executor, siteID, stream, checkpoint, window)
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

// nothing is a site with no contacts and no orders.
func nothing(path, _ string) reply {
	if strings.HasPrefix(path, "/contacts/") {
		return reply{body: noContacts}
	}
	return reply{body: noOrders}
}

func TestTheSiteIsTheAccount(t *testing.T) {
	// Letters in the ID show that it is written one way, however it was typed.
	const lettered = "abcdef11-2222-3333-4444-555555555555"
	each(t, nothing, func(t *testing.T, executor integrations.Executor, s *api) {
		s.site = lettered
		for name, typed := range map[string]string{
			"the ID":                    lettered,
			"a page of the dashboard":   " https://manage.wix.com/dashboard/" + strings.ToUpper(lettered) + "/home ",
			"an address with a query":   "manage.wix.com/dashboard/" + lettered + "?ref=a/b",
			"an address with an anchor": "https://manage.wix.com/dashboard/" + lettered + "#top",
		} {
			t.Run(name, func(t *testing.T) {
				report := check(t, executor, map[string]string{"apiKey": "example-key", "siteId": typed})
				assert.Equal(t, lettered, report.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
		}
	})
}

func TestWhatNamesNoSiteIsRefused(t *testing.T) {
	each(t, nothing, func(t *testing.T, executor integrations.Executor, s *api) {
		for name, typed := range map[string]string{"empty": "", "a domain": "example.com", "an ID with a path": siteID + "/../x"} {
			t.Run(name, func(t *testing.T) {
				report := check(t, executor, map[string]string{"apiKey": "example-key", "siteId": typed})
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
			})
		}
		t.Run("another account", func(t *testing.T) {
			page := readAs(t, executor, otherSite, "contacts", "", nil)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, page.GetIssue().GetKind())
		})
		assert.Empty(t, s.calls)
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"refused key":  {401, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"unknown site": {404, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"bad request":  {400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":     {301, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"no app":       {428, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			answer := fixed(reply{status: test.status, body: `{"message":"example-key jane@example.com"}`})
			each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
				report := check(t, executor, credentials)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				assert.NotContains(t, report.String(), "example-key")
				assert.NotContains(t, report.String(), "jane@")
				for _, stream := range []string{"contacts", "orders"} {
					page := read(t, executor, stream, "", past)
					assert.Equal(t, test.want, page.GetIssue().GetKind(), stream)
					assert.False(t, page.GetComplete(), stream)
					assert.Empty(t, page.GetOperations(), stream)
				}
			})
		})
	}
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	each(t, func(path, _ string) reply {
		if strings.HasPrefix(path, "/contacts/") {
			return reply{body: noContacts}
		}
		return reply{status: 403}
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		streams := report.GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "contacts", streams[0].GetId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, streams[0].GetAvailability())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[1].GetIssue().GetKind())
	})
}

func TestContactsAndTheirConsent(t *testing.T) {
	each(t, fixed(reply{body: sampleContacts}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "contacts", "", nil)
		assert.True(t, page.GetComplete())
		got := lo.Map(page.GetOperations(), func(operation *v1.ImportOperation, _ int) *v1.Customer { return operation.GetCustomer() })
		assert.Empty(t, cmp.Diff([]*v1.Customer{
			{
				ExternalId: "0b000000-0000-4000-8000-000000000001", Email: "jane@example.com", Phone: "+15550100100",
				FirstName: "Jane", LastName: "Doe", Locale: "en-US",
				EmailSubscription: &v1.EmailSubscription{
					State:      v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED,
					RecordedAt: timestamppb.New(time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)),
				},
			},
			{
				ExternalId: "0b000000-0000-4000-8000-000000000002", Email: "john@example.com",
				EmailSubscription: &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED},
			},
			{ExternalId: "0b000000-0000-4000-8000-000000000003", Email: "pending@example.com"},
			{ExternalId: "0b000000-0000-4000-8000-000000000004", Email: "unknown@example.com"},
		}, got, protocmp.Transform()))
	})
}

func TestContactsChangedInAPeriodPageToTheEnd(t *testing.T) {
	more := jsontest.Edit(t, sampleContacts,
		jsontest.Replace("/pagingMetadata/cursors", object{"next": "second"}), jsontest.Replace("/pagingMetadata/hasNext", true))
	answer := func(_, body string) reply {
		if cursor(body) == "second" {
			return reply{body: noContacts}
		}
		return reply{body: more}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-07-01T09:00:00.5Z", UpdatedUntil: "2026-07-01T09:30:00Z"}
		first := read(t, executor, "contacts", "", window)
		assert.Nil(t, first.GetIssue())
		assert.False(t, first.GetComplete())
		assert.Empty(t, first.GetOperations(), "changes after the period are left to the next one")
		last := read(t, executor, "contacts", string(first.GetCheckpoint()), window)
		assert.True(t, last.GetComplete())
		require.Len(t, s.bodies, 2)
		jsontest.Same(t, []byte(s.bodies[0]), `{"query":{"filter":{"updatedDate":{"$gte":"2026-07-01T08:59:59.5Z"}},
			"sort":[{"fieldName":"createdDate","order":"ASC"}],"cursorPaging":{"limit":100}}}`)
		jsontest.Same(t, []byte(s.bodies[1]), `{"query":{"cursorPaging":{"limit":100,"cursor":"second"}}}`)
	})
}

// orderWith is the order of testdata after changes.
func orderWith(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	if len(changes) == 0 {
		return sampleOrder
	}
	return jsontest.Edit(t, sampleOrder, changes...)
}

func shop(order string, refunds ...object) func(string, string) reply {
	return func(path, _ string) reply {
		switch path {
		case "/ecom/v1/payments/list-by-ids":
			return reply{body: jsontest.Of(object{"orderTransactions": list{
				object{"orderId": orderID, "payments": list{}, "refunds": append([]object{}, refunds...)},
			}})}
		case "/ecom/v1/orders/search":
			return reply{body: jsontest.Of(object{"orders": list{json.RawMessage(order)}, "metadata": object{"hasNext": false}})}
		default:
			return reply{body: jsontest.Of(object{"order": json.RawMessage(order)})}
		}
	}
}

// onlyOrder is the order of a page that has nothing else.
func onlyOrder(t *testing.T, page *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	require.Len(t, page.GetOperations(), 1)
	order := page.GetOperations()[0].GetEvent().GetOrder()
	require.NotNil(t, order)
	return order
}

// liveOrder is the order a notification was resolved to.
func liveOrder(t *testing.T, response *v1.ResolveNotificationResponse) *v1.Order {
	t.Helper()
	items := response.GetOperations().GetItems()
	require.Len(t, items, 1)
	require.NotNil(t, items[0].GetOrder())
	return items[0].GetOrder()
}

var sample = &v1.Order{
	ExternalId: orderID, OccurredAt: "2026-07-26T13:11:21.551Z", UpdatedAt: "2026-07-26T13:12:00Z",
	Currency: "EUR", Total: "27.5", Email: "jane@example.com",
	Lines: []*v1.OrderLine{{
		ProductId: "0d000000-0000-4000-8000-000000000004", VariantId: "0e000000-0000-4000-8000-000000000005",
		Name: "Journal", Sku: "J-1", Quantity: "2", UnitPrice: "12.5",
	}},
}

func payment(status string) jsontest.Change { return jsontest.Replace("/paymentStatus", status) }

func received(amount string) jsontest.Change {
	return jsontest.Replace("/balanceSummary/paid/amount", amount)
}

func TestWhichOrdersWerePaid(t *testing.T) {
	status := func(value string) jsontest.Change { return jsontest.Replace("/status", value) }
	for name, test := range map[string]struct {
		changes   []jsontest.Change
		total     string // empty when the order is not reported
		cancelled string
	}{
		"paid":                      {nil, "27.5", ""},
		"paid, not approved":        {[]jsontest.Change{status("INITIALIZED")}, "27.5", ""},
		"not paid":                  {[]jsontest.Change{payment("NOT_PAID"), received("0")}, "", ""},
		"pending payment":           {[]jsontest.Change{payment("PENDING"), received("0")}, "", ""},
		"declined":                  {[]jsontest.Change{payment("DECLINED"), received("0")}, "", ""},
		"rejected":                  {[]jsontest.Change{status("REJECTED")}, "", ""},
		"free":                      {[]jsontest.Change{jsontest.Replace("/priceSummary/total/amount", "0"), received("0")}, "", ""},
		"a deposit":                 {[]jsontest.Change{payment("PARTIALLY_PAID"), received("10")}, "", ""},
		"a deposit, then cancelled": {[]jsontest.Change{payment("PARTIALLY_PAID"), received("10"), status("CANCELED")}, "10", "2026-07-26T13:12:00Z"},
		"cancelled after payment":   {[]jsontest.Change{status("CANCELED")}, "27.5", "2026-07-26T13:12:00Z"},
		"a test order":              {[]jsontest.Change{jsontest.Add("/demo", true)}, "", ""},
		"bought after the request":  {[]jsontest.Change{jsontest.Replace("/purchasedDate", "2027-07-26T13:11:21.551Z")}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(orderWith(t, test.changes...)), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				assert.True(t, page.GetComplete())
				if test.total == "" {
					assert.Empty(t, page.GetOperations())
					return
				}
				order := onlyOrder(t, page)
				assert.Equal(t, test.total, order.GetTotal())
				assert.Equal(t, test.cancelled, order.GetCancelledAt())
			})
		})
	}
}

// assertSkipped checks that the page names the order as one that cannot be recorded, and nothing else.
func assertSkipped(t *testing.T, page *v1.ReadImportPageResponse) {
	t.Helper()
	require.Len(t, page.GetOperations(), 1)
	skipped := page.GetOperations()[0].GetSkipped()
	assert.Equal(t, orderID, skipped.GetExternalId())
	assert.Equal(t, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE, skipped.GetReason())
}

func TestAnOrderWithoutAnEmailIsNamedAsSkipped(t *testing.T) {
	order := orderWith(t, jsontest.Replace("/buyerInfo/email", ""))
	each(t, shop(order), func(t *testing.T, executor integrations.Executor, _ *api) {
		assertSkipped(t, read(t, executor, "orders", "", past))
	})
}

func refund(id, created string, transactions ...object) object {
	return object{"id": id, "createdDate": created, "transactions": transactions}
}

func returned(amount, status string) object {
	return object{"amount": object{"amount": amount}, "refundStatus": status}
}

func TestARefundedOrder(t *testing.T) {
	refunds := []object{
		refund("r2", "2026-07-29T10:00:00Z", returned("2.00", "FAILED")),
		refund("r3", "2026-07-30T10:00:00Z", returned("5", "SUCCEEDED"), returned("9", "PENDING")),
		refund("r4", "2026-07-30T11:00:00Z", returned("1", "SUCCEEDED"), returned("1", "STARTED")),
		refund("r5", "2026-07-30T12:00:00Z", returned("1", "SUCCEEDED"), returned("1", "SCHEDULED")),
		refund("r1", "2026-07-28T10:00:00Z", returned("3.00", "SUCCEEDED"), returned("1.25", "SUCCEEDED"), returned("9", "FAILED")),
	}
	want := proto.CloneOf(sample)
	want.Refunds = []*v1.OrderRefund{{ExternalId: "r1", OccurredAt: "2026-07-28T10:00:00Z", Total: "4.25"}}
	each(t, shop(orderWith(t, payment("PARTIALLY_REFUNDED")), refunds...), func(t *testing.T, executor integrations.Executor, _ *api) {
		t.Run("imported", func(t *testing.T) {
			assert.Empty(t, cmp.Diff(want, onlyOrder(t, read(t, executor, "orders", "", past)), protocmp.Transform()))
		})
		t.Run("live", func(t *testing.T) {
			assert.Empty(t, cmp.Diff(want, liveOrder(t, resolve(t, executor, siteID, orderID)), protocmp.Transform()))
		})
	})
}

func TestARefundedDeposit(t *testing.T) {
	for _, status := range []string{"PARTIALLY_REFUNDED", "FULLY_REFUNDED"} {
		t.Run(status, func(t *testing.T) {
			order := orderWith(t, payment(status), received("20.00"), jsontest.Replace("/balanceSummary/refunded/amount", "5"))
			each(t, shop(order), func(t *testing.T, executor integrations.Executor, _ *api) {
				assert.Equal(t, "20", onlyOrder(t, read(t, executor, "orders", "", past)).GetTotal())
			})
		})
	}
}

func TestARefundedOrderWhoseTransactionsAreLeftOut(t *testing.T) {
	sold := shop(orderWith(t, payment("PARTIALLY_REFUNDED")))
	answer := func(path, body string) reply {
		if path == "/ecom/v1/payments/list-by-ids" {
			return reply{body: `{"orderTransactions":[]}`}
		}
		return sold(path, body)
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", past)
		assert.True(t, page.GetComplete())
		assertSkipped(t, page)
		assert.Equal(t, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED, resolve(t, executor, siteID, orderID).GetIgnored())
	})
}

func TestACursorLongerThanACheckpoint(t *testing.T) {
	paging := object{"cursors": object{"next": strings.Repeat("c", 8193)}, "hasNext": true}
	answer := func(path, _ string) reply {
		if strings.HasPrefix(path, "/contacts/") {
			return reply{body: jsontest.Of(object{"contacts": list{}, "pagingMetadata": paging})}
		}
		return reply{body: jsontest.Of(object{"orders": list{}, "metadata": paging})}
	}
	for _, stream := range []string{"contacts", "orders"} {
		t.Run(stream, func(t *testing.T) {
			each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, stream, "", past)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Empty(t, page.GetCheckpoint())
			})
		})
	}
}

func TestOrdersPageToTheEnd(t *testing.T) {
	more := jsontest.Of(object{
		"orders": list{json.RawMessage(sampleOrder)}, "metadata": object{"cursors": object{"next": "second"}, "hasNext": true},
	})
	answer := func(_, body string) reply {
		if cursor(body) == "second" {
			return reply{body: noOrders}
		}
		return reply{body: more}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		first := read(t, executor, "orders", "", past)
		assert.False(t, first.GetComplete())
		assert.Empty(t, cmp.Diff(sample, onlyOrder(t, first), protocmp.Transform()))
		last := read(t, executor, "orders", string(first.GetCheckpoint()), past)
		assert.True(t, last.GetComplete())
		unbounded := read(t, executor, "orders", "", nil)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, unbounded.GetIssue().GetKind())
		require.Equal(t, []string{"POST /ecom/v1/orders/search", "POST /ecom/v1/orders/search"}, s.calls)
		jsontest.Same(t, []byte(s.bodies[0]), `{"search":{"filter":{"createdDate":{"$lt":"2026-12-01T00:00:01Z"}},
			"sort":[{"fieldName":"createdDate","order":"ASC"}],"cursorPaging":{"limit":10}}}`)
		jsontest.Same(t, []byte(s.bodies[1]), `{"search":{"cursorPaging":{"limit":10,"cursor":"second"}}}`)
	})
}

func keys(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&private.PublicKey)
	require.NoError(t, err)
	return private, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// token is a webhook body as Wix documents it: a JWT whose data is JSON with more JSON inside.
func token(t *testing.T, method jwt.SigningMethod, key any, eventType string, at time.Time, extra jwt.MapClaims) string {
	t.Helper()
	event := jsontest.Of(object{
		"id": eventID, "entityFqdn": "wix.ecom.v1.order", "slug": "approved", "entityId": orderID,
		"eventTime": at.UTC().Format(time.RFC3339Nano),
	})
	claims := jwt.MapClaims{"data": jsontest.Of(object{"eventType": eventType, "instanceId": "instance", "data": event, "identity": `{}`})}
	maps.Copy(claims, extra)
	signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
	require.NoError(t, err)
	return signed
}

func verify(t *testing.T, executor integrations.Executor, publicKey, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Method: http.MethodPost,
		Url: "https://example.com/hook", Body: []byte(body), Settings: map[string]string{"publicKey": publicKey},
	})
	require.NoError(t, err)
	return response
}

const approved = "wix.ecom.v1.order_approved"

func TestACallbackNamesItsOrder(t *testing.T) {
	private, public := keys(t)
	now := time.Now()
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		for form, key := range map[string]string{
			"as shown": public, "on one line": strings.ReplaceAll(public, "\n", " "), "in base64": base64.StdEncoding.EncodeToString([]byte(public)),
		} {
			for _, event := range []string{approved, "wix.ecom.v1.order_payment_status_updated", "wix.ecom.v1.order_canceled", "wix.ecom.v1.order_transactions_refund_completed"} {
				t.Run(form+"/"+event, func(t *testing.T) {
					response := verify(t, executor, key, token(t, jwt.SigningMethodRS256, private, event, now, nil))
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, response.GetOutcome())
					references := response.GetBusinessEvents().GetNotificationReferences()
					require.Len(t, references, 1)
					assert.Equal(t, "order", references[0].GetKind())
					assert.Equal(t, orderID, references[0].GetId())
					assert.Equal(t, "event:"+eventID, references[0].GetDeliveryId())
				})
			}
		}
		assert.Empty(t, s.calls)
	})
}

func TestACallbackIsRefused(t *testing.T) {
	private, public := keys(t)
	other, _ := keys(t)
	now := time.Now()
	for name, test := range map[string]struct {
		key, body string
		want      v1.CallbackOutcome
	}{
		"another key":   {public, token(t, jwt.SigningMethodRS256, other, approved, now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"a shared key":  {public, token(t, jwt.SigningMethodHS256, []byte(public), approved, now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another hash":  {public, token(t, jwt.SigningMethodRS512, private, approved, now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"unsigned":      {public, token(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, approved, now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"expired":       {public, token(t, jwt.SigningMethodRS256, private, approved, now, jwt.MapClaims{"exp": now.Add(-time.Hour).Unix()}), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"stale":         {public, token(t, jwt.SigningMethodRS256, private, approved, now.Add(-73*time.Hour), nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no token":      {public, `{"data":"x"}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no public key": {"not a key", token(t, jwt.SigningMethodRS256, private, approved, now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another event": {public, token(t, jwt.SigningMethodRS256, private, "wix.ecom.v1.order_updated", now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
				response := verify(t, executor, test.key, test.body)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
				assert.Empty(t, s.calls)
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, account, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: "order", Id: id, DeliveryId: "event:" + eventID},
	})
	require.NoError(t, err)
	return response
}

func TestALiveOrderIsReadFromTheSite(t *testing.T) {
	each(t, shop(sampleOrder), func(t *testing.T, executor integrations.Executor, s *api) {
		assert.Empty(t, cmp.Diff(sample, liveOrder(t, resolve(t, executor, siteID, orderID)), protocmp.Transform()))
		another := resolve(t, executor, otherSite, orderID)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, another.GetIssue().GetKind())
		assert.Equal(t, []string{"GET /ecom/v1/orders/" + orderID}, s.calls)
	})
}

func TestALiveOrderThatCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		status  int
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"an order of another site": {status: 404, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"throttled":                {status: 429, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{status: test.status}), func(t *testing.T, executor integrations.Executor, _ *api) {
				got := resolve(t, executor, siteID, orderID)
				assert.Equal(t, test.ignored, got.GetIgnored())
				assert.Equal(t, test.issue, got.GetIssue().GetKind())
			})
		})
	}
}

func TestALiveOrderThatIsNoEventIsIgnored(t *testing.T) {
	for name, test := range map[string]struct {
		changes []jsontest.Change
		reason  string
	}{
		"not paid": {[]jsontest.Change{payment("NOT_PAID"), received("0")}, "the order was not paid"},
		"no email": {[]jsontest.Change{jsontest.Replace("/buyerInfo/email", "")}, "the order names no one"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(orderWith(t, test.changes...)), func(t *testing.T, executor integrations.Executor, _ *api) {
				items := resolve(t, executor, siteID, orderID).GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.Equal(t, test.reason, items[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(wix.New(&http.Client{Transport: &api{site: siteID, answer: nothing}})))
	integrationstest.SettingsVersions(t, registry, wix.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, siteID, report.GetAccountId())
		})
}

// The list may be left out when it is empty, so the paging tells a page from another answer.
func TestAPageWithoutItsPagingIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"contacts":[],"orders":[],"pagingMetadata":{"hasNext":false},"metadata":{"hasNext":false}}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *api) {
				for _, stream := range []string{"contacts", "orders"} {
					page := read(t, executor, stream, "", past)
					assert.Equal(t, test.want, page.GetIssue().GetKind(), stream)
					assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete(), stream)
					assert.Empty(t, page.GetOperations(), stream)
				}
			})
		})
	}
}
