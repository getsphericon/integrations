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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/wix"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"
)

var (
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/contacts.json
	sampleContacts string
)

const (
	siteID  = "11111111-2222-3333-4444-555555555555"
	orderID = "0a000000-0000-4000-8000-000000000001"
	eventID = "0f000000-0000-4000-8000-000000000009"

	noOrders   = `{"orders":[],"metadata":{"hasNext":false}}`
	noContacts = `{"contacts":[],"pagingMetadata":{"hasNext":false}}`
)

var credentials = map[string]string{"apiKey": "example-key", "siteId": siteID}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers Wix's paths for the site and keeps what it was asked.
type api struct {
	answer func(path, body string) reply
	calls  []string
	bodies []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "www.wixapis.com" ||
		req.Header.Get("Authorization") != "example-key" || req.Header.Get("wix-site-id") != siteID {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	s.calls = append(s.calls, req.Method+" "+req.URL.Path)
	s.bodies = append(s.bodies, strings.TrimSpace(string(body)))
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

func fixed(r reply) func(string, string) reply { return func(string, string) reply { return r } }

func each(t *testing.T, answer func(path, body string) reply, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &api{answer: answer}
			registry := executor.NewRegistry()
			if err := registry.Register(wix.New(&http.Client{Transport: s})); err != nil {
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
		Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	return readAs(t, executor, siteID, stream, checkpoint, window)
}

var past = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}

func TestTheSiteIsTheAccount(t *testing.T) {
	answer := func(path, _ string) reply {
		if strings.HasPrefix(path, "/contacts/") {
			return reply{body: noContacts}
		}
		return reply{body: noOrders}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		for _, typed := range []string{
			siteID, " https://manage.wix.com/dashboard/" + strings.ToUpper(siteID) + "/home ",
			"manage.wix.com/dashboard/" + siteID + "?ref=a/b", "https://manage.wix.com/dashboard/" + siteID + "#top",
		} {
			report := check(t, executor, map[string]string{"apiKey": "example-key", "siteId": typed})
			if report.GetAccountId() != siteID || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("%q: %v", typed, report)
			}
		}
		for _, typed := range []string{"", "example.com", siteID + "/../x"} {
			report := check(t, executor, map[string]string{"apiKey": "example-key", "siteId": typed})
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || report.GetAccountId() != "" {
				t.Errorf("%q: %v", typed, report)
			}
		}
		other := "99999999-2222-3333-4444-555555555555"
		if page := readAs(t, executor, other, "contacts", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("another account: %v", page)
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused key":  {reply{status: 401, body: `{"message":"example-key jane@example.com"}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"unknown site": {reply{status: 404}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"bad request":  {reply{status: 400}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"redirect":     {reply{status: 301}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"no app":       {reply{status: 428}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, s *api) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" ||
					strings.Contains(report.String(), "example-key") || strings.Contains(report.String(), "jane@") {
					t.Errorf("report = %v after %v", report, s.calls)
				}
				for _, stream := range []string{"contacts", "orders"} {
					page := read(t, executor, stream, "", past)
					if page.GetIssue().GetKind() != test.want || page.GetComplete() || len(page.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, page)
					}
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
		streams := report.GetImportStreams()
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(streams) != 2 ||
			streams[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE || streams[1].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("report = %v", report)
		}
	})
}

func TestContactsAndTheirConsent(t *testing.T) {
	each(t, fixed(reply{body: sampleContacts}), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "contacts", "", nil)
		if !page.GetComplete() || len(page.GetOperations()) != 4 {
			t.Fatalf("page = %v", page)
		}
		var states []v1.EmailSubscriptionState
		for _, operation := range page.GetOperations() {
			states = append(states, operation.GetCustomer().GetEmailSubscription().GetState())
		}
		want := []v1.EmailSubscriptionState{1, 2, 0, 0}
		for i := range want {
			if states[i] != want[i] {
				t.Errorf("states = %v", states)
			}
		}
		jane := page.GetOperations()[0].GetCustomer()
		if jane.GetEmail() != "jane@example.com" || jane.GetPhone() != "+15550100100" || jane.GetFirstName() != "Jane" ||
			jane.GetLocale() != "en-US" || jane.GetEmailSubscription().GetRecordedAt().GetSeconds() == 0 {
			t.Errorf("jane = %v", jane)
		}
	})
}

func TestContactsChangedInAPeriodPageToTheEnd(t *testing.T) {
	answer := func(_, body string) reply {
		if strings.Contains(body, `"cursor":"second"`) {
			return reply{body: noContacts}
		}
		return reply{body: strings.Replace(sampleContacts, `"cursors": {}, "hasNext": false`, `"cursors": {"next":"second"}, "hasNext": true`, 1)}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-07-01T09:00:00.5Z", UpdatedUntil: "2026-07-01T09:30:00Z"}
		first := read(t, executor, "contacts", "", window)
		if first.GetComplete() || len(first.GetOperations()) != 0 {
			t.Fatalf("changes after the period are left to the next one: %v", first)
		}
		if last := read(t, executor, "contacts", string(first.GetCheckpoint()), window); !last.GetComplete() {
			t.Fatalf("last = %v", last)
		}
		if want := `{"query":{"filter":{"updatedDate":{"$gte":"2026-07-01T08:59:59.5Z"}},"sort":[{"fieldName":"createdDate","order":"ASC"}],"cursorPaging":{"limit":100}}}`; s.bodies[0] != want {
			t.Errorf("first = %s", s.bodies[0])
		}
		if want := `{"query":{"cursorPaging":{"limit":100,"cursor":"second"}}}`; s.bodies[1] != want {
			t.Errorf("second = %s", s.bodies[1])
		}
	})
}

func orderWith(replacements ...string) string {
	return strings.NewReplacer(replacements...).Replace(sampleOrder)
}

func shop(order, refunds string) func(string, string) reply {
	return func(path, _ string) reply {
		switch path {
		case "/ecom/v1/payments/list-by-ids":
			return reply{body: `{"orderTransactions":[{"orderId":"` + orderID + `","payments":[],"refunds":[` + refunds + `]}]}`}
		case "/ecom/v1/orders/search":
			return reply{body: `{"orders":[` + order + `],"metadata":{"hasNext":false}}`}
		default:
			return reply{body: `{"order":` + order + `}`}
		}
	}
}

var sample = &v1.Order{
	ExternalId: orderID, OccurredAt: "2026-07-26T13:11:21.551Z", UpdatedAt: "2026-07-26T13:12:00Z",
	Currency: "EUR", Total: "27.5", Email: "jane@example.com",
	Lines: []*v1.OrderLine{{
		ProductId: "0d000000-0000-4000-8000-000000000004", VariantId: "0e000000-0000-4000-8000-000000000005",
		Name: "Journal", Sku: "J-1", Quantity: "2", UnitPrice: "12.5",
	}},
}

func TestWhichOrdersWerePaid(t *testing.T) {
	const paid, approved = `"paymentStatus": "PAID"`, `"status": "APPROVED"`
	const unpaid = `"paid": {"amount": "0"}`
	const inFull = `"paid": {"amount": "27.50"}`
	for name, test := range map[string]struct {
		order string
		total string // empty when the order is not reported
	}{
		"paid":                      {sampleOrder, "27.5"},
		"paid, not approved":        {orderWith(approved, `"status": "INITIALIZED"`), "27.5"},
		"not paid":                  {orderWith(paid, `"paymentStatus": "NOT_PAID"`, inFull, unpaid), ""},
		"pending payment":           {orderWith(paid, `"paymentStatus": "PENDING"`, inFull, unpaid), ""},
		"declined":                  {orderWith(paid, `"paymentStatus": "DECLINED"`, inFull, unpaid), ""},
		"rejected":                  {orderWith(approved, `"status": "REJECTED"`), ""},
		"free":                      {orderWith(`"27.50", "formattedAmount"`, `"0", "formattedAmount"`, inFull, unpaid), ""},
		"a deposit":                 {orderWith(paid, `"paymentStatus": "PARTIALLY_PAID"`, inFull, `"paid": {"amount": "10"}`), ""},
		"a deposit, then cancelled": {orderWith(paid, `"paymentStatus": "PARTIALLY_PAID"`, inFull, `"paid": {"amount": "10"}`, approved, `"status": "CANCELED"`), "10"},
		"cancelled after payment":   {orderWith(approved, `"status": "CANCELED"`), "27.5"},
		"a test order":              {orderWith(`"archived": false`, `"demo": true`), ""},
		"bought after the request":  {orderWith(`"purchasedDate": "2026-07`, `"purchasedDate": "2027-07`), ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(test.order, ""), func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				var total, cancelled string
				for _, operation := range page.GetOperations() {
					order := operation.GetEvent().GetOrder()
					total, cancelled = order.GetTotal(), order.GetCancelledAt()
				}
				if !page.GetComplete() || total != test.total || (total != "" && (cancelled != "") != strings.Contains(name, "cancelled")) {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestAnOrderWithoutAnEmailIsNamedAsSkipped(t *testing.T) {
	each(t, shop(orderWith(`"email": "jane@example.com"`, `"email": ""`), ""), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", past)
		if len(page.GetOperations()) != 1 || page.GetOperations()[0].GetSkipped().GetExternalId() != orderID {
			t.Errorf("page = %v", page)
		}
	})
}

const refunds = `{"id":"r2","createdDate":"2026-07-29T10:00:00Z","transactions":[{"amount":{"amount":"2.00"},"refundStatus":"FAILED"}]},
{"id":"r3","createdDate":"2026-07-30T10:00:00Z","transactions":[{"amount":{"amount":"5"},"refundStatus":"SUCCEEDED"},{"amount":{"amount":"9"},"refundStatus":"PENDING"}]},
{"id":"r4","createdDate":"2026-07-30T11:00:00Z","transactions":[{"amount":{"amount":"1"},"refundStatus":"STARTED"}]},
{"id":"r5","createdDate":"2026-07-30T12:00:00Z","transactions":[{"amount":{"amount":"1"},"refundStatus":"SCHEDULED"}]},
{"id":"r1","createdDate":"2026-07-28T10:00:00Z","transactions":[{"amount":{"amount":"3.00"},"refundStatus":"SUCCEEDED"},{"amount":{"amount":"1.25"},"refundStatus":"SUCCEEDED"},{"amount":{"amount":"9"},"refundStatus":"FAILED"}]}`

func TestARefundedOrder(t *testing.T) {
	order := orderWith(`"paymentStatus": "PAID"`, `"paymentStatus": "PARTIALLY_REFUNDED"`)
	want := proto.Clone(sample).(*v1.Order)
	want.Refunds = []*v1.OrderRefund{{ExternalId: "r1", OccurredAt: "2026-07-28T10:00:00Z", Total: "4.25"}}
	each(t, shop(order, refunds), func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", past)
		if len(page.GetOperations()) != 1 || !proto.Equal(page.GetOperations()[0].GetEvent().GetOrder(), want) {
			t.Errorf("imported = %v", page)
		}
		items := resolve(t, executor, siteID, orderID).GetOperations().GetItems()
		if len(items) != 1 || !proto.Equal(items[0].GetOrder(), want) {
			t.Errorf("live = %v", items)
		}
	})
}

func TestARefundedDeposit(t *testing.T) {
	for _, status := range []string{"PARTIALLY_REFUNDED", "FULLY_REFUNDED"} {
		order := orderWith(`"paymentStatus": "PAID"`, `"paymentStatus": "`+status+`"`,
			`"paid": {"amount": "27.50"}, "refunded": {"amount": "0"}`, `"paid": {"amount": "20.00"}, "refunded": {"amount": "5"}`)
		each(t, shop(order, ""), func(t *testing.T, executor integrations.Executor, _ *api) {
			page := read(t, executor, "orders", "", past)
			if len(page.GetOperations()) != 1 || page.GetOperations()[0].GetEvent().GetOrder().GetTotal() != "20" {
				t.Errorf("%s = %v", status, page)
			}
		})
	}
}

func TestARefundedOrderWhoseTransactionsAreLeftOut(t *testing.T) {
	order := orderWith(`"paymentStatus": "PAID"`, `"paymentStatus": "PARTIALLY_REFUNDED"`)
	answer := func(path, body string) reply {
		if path == "/ecom/v1/payments/list-by-ids" {
			return reply{body: `{"orderTransactions":[]}`}
		}
		return shop(order, "")(path, body)
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		page := read(t, executor, "orders", "", past)
		if !page.GetComplete() || len(page.GetOperations()) != 1 || page.GetOperations()[0].GetSkipped().GetExternalId() != orderID {
			t.Errorf("imported = %v", page)
		}
		if got := resolve(t, executor, siteID, orderID); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
			t.Errorf("live = %v", got)
		}
	})
}

func TestACursorLongerThanACheckpoint(t *testing.T) {
	long := `"cursors":{"next":"` + strings.Repeat("c", 8193) + `"},"hasNext":true`
	answer := func(path, _ string) reply {
		if strings.HasPrefix(path, "/contacts/") {
			return reply{body: `{"contacts":[],"pagingMetadata":{` + long + `}}`}
		}
		return reply{body: `{"orders":[],"metadata":{` + long + `}}`}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *api) {
		for _, stream := range []string{"contacts", "orders"} {
			page := read(t, executor, stream, "", past)
			if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED || page.GetComplete() || len(page.GetCheckpoint()) != 0 {
				t.Errorf("%s = %v", stream, page)
			}
		}
	})
}

func TestOrdersPageToTheEnd(t *testing.T) {
	answer := func(_, body string) reply {
		if strings.Contains(body, `"cursor":"second"`) {
			return reply{body: noOrders}
		}
		return reply{body: `{"orders":[` + sampleOrder + `],"metadata":{"cursors":{"next":"second"},"hasNext":true}}`}
	}
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *api) {
		first := read(t, executor, "orders", "", past)
		if first.GetComplete() || len(first.GetOperations()) != 1 || !proto.Equal(first.GetOperations()[0].GetEvent().GetOrder(), sample) {
			t.Fatalf("first = %v", first)
		}
		if last := read(t, executor, "orders", string(first.GetCheckpoint()), past); !last.GetComplete() {
			t.Fatalf("last = %v", last)
		}
		if !strings.Contains(s.bodies[0], `"createdDate":{"$lt":"2026-12-01T00:00:01Z"}`) || !strings.Contains(s.bodies[0], `"limit":10}`) || len(s.calls) != 2 {
			t.Errorf("calls = %v %v", s.calls, s.bodies)
		}
		if page := read(t, executor, "orders", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("without bounds: %v", page)
		}
	})
}

func keys(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&private.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return private, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// token is a webhook body as Wix documents it: a JWT whose data is JSON with more JSON inside.
func token(t *testing.T, method jwt.SigningMethod, key any, eventType string, at time.Time, extra jwt.MapClaims) string {
	t.Helper()
	event, err := json.Marshal(map[string]any{
		"id": eventID, "entityFqdn": "wix.ecom.v1.order", "slug": "approved", "entityId": orderID,
		"eventTime": at.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{"eventType": eventType, "instanceId": "instance", "data": string(event), "identity": `{}`})
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{"data": string(data)}
	for name, value := range extra {
		claims[name] = value
	}
	signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func verify(t *testing.T, executor integrations.Executor, publicKey, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}, Method: http.MethodPost,
		Url: "https://example.com/hook", Body: []byte(body), Settings: map[string]string{"publicKey": publicKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCallbacks(t *testing.T) {
	private, public := keys(t)
	other, _ := keys(t)
	const approved = "wix.ecom.v1.order_approved"
	now := time.Now()
	good := token(t, jwt.SigningMethodRS256, private, approved, now, nil)
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *api) {
		for _, key := range []string{public, strings.ReplaceAll(public, "\n", " "), base64.StdEncoding.EncodeToString([]byte(public))} {
			for _, event := range []string{approved, "wix.ecom.v1.order_payment_status_updated", "wix.ecom.v1.order_canceled", "wix.ecom.v1.order_transactions_refund_completed"} {
				response := verify(t, executor, key, token(t, jwt.SigningMethodRS256, private, event, now, nil))
				references := response.GetBusinessEvents().GetNotificationReferences()
				if len(references) != 1 || references[0].GetId() != orderID || references[0].GetDeliveryId() != "event:"+eventID {
					t.Fatalf("%s = %v", event, response)
				}
			}
		}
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
			"no public key": {"not a key", good, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another event": {public, token(t, jwt.SigningMethodRS256, private, "wix.ecom.v1.order_updated", now, nil), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		} {
			if response := verify(t, executor, test.key, test.body); response.GetOutcome() != test.want || response.GetBusinessEvents() != nil {
				t.Errorf("%s = %v", name, response)
			}
		}
		if len(s.calls) != 0 {
			t.Errorf("verification called %v", s.calls)
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, account, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: wix.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: "order", Id: id, DeliveryId: "event:" + eventID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestALiveOrderIsReadFromTheSite(t *testing.T) {
	each(t, shop(sampleOrder, ""), func(t *testing.T, executor integrations.Executor, s *api) {
		items := resolve(t, executor, siteID, orderID).GetOperations().GetItems()
		if len(items) != 1 || !proto.Equal(items[0].GetOrder(), sample) {
			t.Fatalf("items = %v", items)
		}
		if len(s.calls) != 1 || s.calls[0] != "GET /ecom/v1/orders/"+orderID {
			t.Errorf("calls = %v", s.calls)
		}
		if got := resolve(t, executor, "99999999-2222-3333-4444-555555555555", orderID); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("another account = %v", got)
		}
	})
	each(t, fixed(reply{status: 404}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, siteID, orderID); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("an order of another site = %v", got)
		}
	})
	each(t, fixed(reply{status: 429}), func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, siteID, orderID); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED {
			t.Errorf("throttled = %v", got)
		}
	})
	for name, order := range map[string]string{
		"not paid": orderWith(`"paymentStatus": "PAID"`, `"paymentStatus": "NOT_PAID"`, `"paid": {"amount": "27.50"}`, `"paid": {"amount": "0"}`),
		"no email": orderWith(`"email": "jane@example.com"`, `"email": ""`),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, shop(order, ""), func(t *testing.T, executor integrations.Executor, _ *api) {
				items := resolve(t, executor, siteID, orderID).GetOperations().GetItems()
				if len(items) != 1 || items[0].GetIgnore() == nil {
					t.Errorf("items = %v", items)
				}
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	s := &api{answer: func(path, _ string) reply {
		if strings.HasPrefix(path, "/contacts/") {
			return reply{body: noContacts}
		}
		return reply{body: noOrders}
	}}
	if err := registry.Register(wix.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, wix.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: wix.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != siteID {
				t.Fatalf("check returned %v, %v", report, err)
			}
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
					if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) || len(page.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, page)
					}
				}
			})
		})
	}
}
