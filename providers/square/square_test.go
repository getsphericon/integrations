package square_test

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/square"
	"google.golang.org/protobuf/proto"
)

var (
	//go:embed testdata/order.json
	sampleOrder string
	//go:embed testdata/payment.json
	samplePayment string
	//go:embed testdata/customer.json
	sampleCustomer string
	//go:embed testdata/webhook.json
	sampleWebhook string
)

const (
	merchantID = "6SSW7HV8K2ST5"
	orderID    = "CAISENgvlJ6jLWAzERDzjyHVybY"
	address    = "https://example.com/hook"
	key        = "a-signature-key"
)

var credentials = map[string]string{"accessToken": "example-token"}

type reply struct {
	status  int
	body    string
	failure error
}

// api answers "METHOD /path" with the routes, and keeps what it was asked.
type api struct {
	host    string
	routes  map[string]reply
	answer  func(req *http.Request) (reply, bool)
	calls   []string
	queries []string
	bodies  []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != s.host || req.Header.Get("Authorization") != "Bearer example-token" ||
		req.Header.Get("Square-Version") == "" {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + req.URL.Path
	s.calls = append(s.calls, call)
	s.queries = append(s.queries, req.URL.RawQuery)
	body := ""
	if req.Body != nil {
		content, _ := io.ReadAll(req.Body)
		body = string(content)
		req.Body = io.NopCloser(strings.NewReader(body))
	}
	s.bodies = append(s.bodies, body)
	r, found := reply{}, false
	if s.answer != nil {
		r, found = s.answer(req)
	}
	if !found {
		r, found = s.routes[call]
	}
	if !found {
		r = reply{status: 404, body: `{"errors":[{"code":"NOT_FOUND","detail":"secret detail"}]}`}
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

// shop is a seller with one location, one paid order and its buyer.
func shop(order string, extra map[string]reply) *api {
	routes := map[string]reply{
		"GET /v2/merchants/me":             {body: `{"merchant":{"id":"` + merchantID + `","country":"US"}}`},
		"GET /v2/locations":                {body: `{"locations":[{"id":"057P5VYJ4A5X1"}]}`},
		"POST /v2/orders/search":           {body: `{"orders":[` + order + `]}`},
		"GET /v2/orders/" + orderID:        {body: `{"order":` + order + `}`},
		"GET /v2/payments/PAY1":            {body: `{"payment":` + samplePayment + `}`},
		"POST /v2/customers/bulk-retrieve": {body: `{"responses":{"JDKYHBWT1D4F8MFH63DBMEN8Y4":{"customer":` + sampleCustomer + `}}}`},
		"POST /v2/orders/batch-retrieve":   {body: `{"orders":[` + sampleOrder + `]}`},
		"GET /v2/customers":                {body: `{"customers":[` + sampleCustomer + `]}`},
		"POST /v2/customers/search":        {body: `{"customers":[` + sampleCustomer + `]}`},
	}
	for call, r := range extra {
		routes[call] = r
	}
	return &api{host: "connect.squareup.com", routes: routes}
}

func each(t *testing.T, make func() *api, run func(t *testing.T, executor integrations.Executor, s *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := make()
			registry := executor.NewRegistry()
			if err := registry.Register(square.New(&http.Client{Transport: s})); err != nil {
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

func plain() *api { return shop(sampleOrder, nil) }

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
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
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

var (
	past    = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}
	changes = &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"}
)

func TestTheMerchantIsTheAccount(t *testing.T) {
	each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, credentials)
		if report.GetAccountId() != merchantID || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("report = %v", report)
		}
		for _, wrong := range []map[string]string{{}, {"accessToken": "example-token", "environment": "staging"}} {
			if report := check(t, executor, wrong); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("%v: %v", wrong, report)
			}
		}
	})
	each(t, func() *api {
		s := plain()
		s.host = "connect.squareupsandbox.com"
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *api) {
		report := check(t, executor, map[string]string{"accessToken": "example-token", "environment": "sandbox"})
		if report.GetAccountId() != "sandbox-"+merchantID {
			t.Errorf("report = %v", report)
		}
	})
}

func TestAnotherSellersTokenIsRefused(t *testing.T) {
	other := map[string]reply{"GET /v2/merchants/me": {body: `{"merchant":{"id":"OTHER"}}`}}
	each(t, func() *api { return shop(sampleOrder, other) }, func(t *testing.T, executor integrations.Executor, s *api) {
		for _, stream := range []string{"customers", "orders"} {
			window := past
			if stream == "customers" {
				window = nil
			}
			if page := read(t, executor, stream, "", window); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("%s = %v", stream, page)
			}
		}
		if got := resolve(t, executor, "order", orderID); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("resolve = %v", got)
		}
		if got := subscribe(t, executor, true); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("subscribe = %v", got)
		}
		for _, call := range s.calls {
			if call != "GET /v2/merchants/me" {
				t.Errorf("read %s of another seller", call)
			}
		}
	})
}

func TestWhatAnAnswerMeans(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused token": {reply{status: 401}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no permission": {reply{status: 403}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"not found":     {reply{status: 404}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"bad request":   {reply{status: 400}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"throttled":     {reply{status: 429}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"redirect":      {reply{status: 302}, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"server error":  {reply{status: 500}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"not JSON":      {reply{body: `<html>Back soon</html>`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"no answer":     {reply{failure: io.ErrUnexpectedEOF}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			broken := func() *api {
				return &api{host: "connect.squareup.com", answer: func(*http.Request) (reply, bool) { return test.reply, true }}
			}
			each(t, broken, func(t *testing.T, executor integrations.Executor, s *api) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" {
					t.Errorf("report = %v", report)
				}
				for _, stream := range []string{"customers", "orders"} {
					window := past
					if stream == "customers" {
						window = nil
					}
					page := read(t, executor, stream, "", window)
					if page.GetIssue().GetKind() != test.want || page.GetComplete() || len(page.GetOperations()) != 0 {
						t.Errorf("%s = %v", stream, page)
					}
				}
				// One call each: no redirect is followed with the token.
				if len(s.calls) != 3 {
					t.Errorf("calls = %v", s.calls)
				}
			})
		})
	}
}

func TestCustomers(t *testing.T) {
	pages := func() *api {
		s := plain()
		s.answer = func(req *http.Request) (reply, bool) {
			if req.URL.Path != "/v2/customers" {
				return reply{}, false
			}
			switch req.URL.Query().Get("cursor") {
			case "":
				return reply{body: `{"customers":[` + sampleCustomer + `],"cursor":"next"}`}, true
			case "expired":
				return reply{status: 400, body: `{"errors":[{"code":"INVALID_CURSOR"}]}`}, true
			}
			return reply{body: `{"customers":[{"id":"C2","phone_number":"+15555550100"}]}`}, true
		}
		return s
	}
	each(t, pages, func(t *testing.T, executor integrations.Executor, s *api) {
		first := read(t, executor, "customers", "", nil)
		customer := first.GetOperations()[0].GetCustomer()
		if customer.GetEmail() != "jane@example.com" || customer.GetPhone() != "+14155550100" || customer.GetFirstName() != "Jane" ||
			customer.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED || first.GetComplete() {
			t.Fatalf("page = %v", first)
		}
		second := read(t, executor, "customers", string(first.GetCheckpoint()), nil)
		if !second.GetComplete() || second.GetOperations()[0].GetCustomer().GetEmailSubscription() != nil {
			t.Fatalf("page = %v", second)
		}
		again := read(t, executor, "customers", `{"c":"expired"}`, nil)
		if again.GetIssue().GetKind() != 0 || again.GetComplete() || string(again.GetCheckpoint()) != "{}" {
			t.Errorf("an expired cursor = %v", again)
		}
		read(t, executor, "customers", "", changes)
		body := s.bodies[len(s.bodies)-1]
		for _, part := range []string{`"start_at":"2026-12-01T09:59:59Z"`, `"end_at":"2026-12-01T11:00:01Z"`, `"updated_at"`} {
			if !strings.Contains(body, part) {
				t.Errorf("search %s lacks %s", body, part)
			}
		}
	})
}

func orderOf(t *testing.T, page *v1.ReadImportPageResponse) *v1.Order {
	t.Helper()
	if page.GetIssue().GetKind() != 0 || len(page.GetOperations()) != 1 {
		t.Fatalf("page = %v", page)
	}
	return page.GetOperations()[0].GetEvent().GetOrder()
}

func TestAPastOrder(t *testing.T) {
	each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
		order := orderOf(t, read(t, executor, "orders", "", past))
		want := &v1.Order{
			ExternalId: orderID, OccurredAt: "2026-03-03T20:25:04Z", UpdatedAt: "2026-03-03T20:25:05Z",
			Currency: "USD", Total: "18.00", Email: "jane@example.com",
			Lines: []*v1.OrderLine{
				{VariantId: "W62UWFY35CWMYGVWK6TWJDNI", Name: "Coffee beans", Quantity: "2", UnitPrice: "5.00"},
				{Quantity: "1", UnitPrice: "8.00"},
			},
		}
		if !proto.Equal(order, want) {
			t.Errorf("order = %v", order)
		}
		for i, call := range s.calls {
			if call == "POST /v2/orders/search" && !strings.Contains(s.bodies[i], `"sort_field":"CREATED_AT"`) {
				t.Errorf("search = %s", s.bodies[i])
			}
		}
	})
}

func TestWhichOrdersAreReported(t *testing.T) {
	orderWith := func(replacements ...string) string { return strings.NewReplacer(replacements...).Replace(sampleOrder) }
	paymentWith := func(replacements ...string) reply {
		return reply{body: `{"payment":` + strings.NewReplacer(replacements...).Replace(samplePayment) + `}`}
	}
	noCustomer := `"customer_id": "JDKYHBWT1D4F8MFH63DBMEN8Y4",`
	for name, test := range map[string]struct {
		order string
		extra map[string]reply
		email string
		at    string
	}{
		"paid":          {sampleOrder, nil, "jane@example.com", ""},
		"draft":         {orderWith(`"state": "COMPLETED"`, `"state": "DRAFT"`), nil, "", ""},
		"no tender":     {orderWith(`"tenders"`, `"other"`), nil, "", ""},
		"no sale":       {orderWith(`"type": "CARD"`, `"type": "NO_SALE"`), nil, "", ""},
		"only approved": {sampleOrder, map[string]reply{"GET /v2/payments/PAY1": paymentWith(`"COMPLETED"`, `"APPROVED"`)}, "", ""},
		"failed":        {sampleOrder, map[string]reply{"GET /v2/payments/PAY1": paymentWith(`"COMPLETED"`, `"FAILED"`)}, "", ""},
		"voided tender of no payment": {
			orderWith(`"CAPTURED"`, `"VOIDED"`), map[string]reply{"GET /v2/payments/PAY1": {status: 404}}, "", "",
		},
		"cash of no payment": {
			orderWith(`"card_details": { "status": "CAPTURED" }, `, ""), map[string]reply{"GET /v2/payments/PAY1": {status: 404}}, "jane@example.com", "",
		},
		"nobody named": {orderWith(noCustomer, ""), nil, "", ""},
		"customer of the payment": {
			orderWith(noCustomer, ""),
			map[string]reply{"GET /v2/payments/PAY1": paymentWith(`"source_type"`, `"customer_id": "JDKYHBWT1D4F8MFH63DBMEN8Y4", "source_type"`)},
			"jane@example.com", "",
		},
		"address given with the payment": {
			orderWith(noCustomer, ""),
			map[string]reply{"GET /v2/payments/PAY1": paymentWith(`"source_type"`, `"buyer_email_address": "buyer@example.com", "source_type"`)},
			"buyer@example.com", "",
		},
		"another who collects the pickup": {
			orderWith(noCustomer, `"fulfillments":[{"type":"PICKUP","pickup_details":{"recipient":{"customer_id":"OTHER","email_address":"pickup@example.com"}}}],`),
			nil, "", "",
		},
		"the customer collects the pickup": {
			orderWith(`"state"`, `"fulfillments":[{"type":"PICKUP","pickup_details":{"recipient":{"customer_id":"JDKYHBWT1D4F8MFH63DBMEN8Y4","email_address":"pickup@example.com"}}}],"state"`),
			map[string]reply{"POST /v2/customers/bulk-retrieve": {body: `{"responses":{"JDKYHBWT1D4F8MFH63DBMEN8Y4":{"customer":{}}}}`}},
			"pickup@example.com", "",
		},
		"the payment's customer, the order's having no address": {
			orderWith(`"customer_id": "JDKYHBWT1D4F8MFH63DBMEN8Y4"`, `"customer_id": "BARE"`),
			map[string]reply{
				"GET /v2/payments/PAY1":            paymentWith(`"source_type"`, `"customer_id": "JDKYHBWT1D4F8MFH63DBMEN8Y4", "source_type"`),
				"POST /v2/customers/bulk-retrieve": {body: `{"responses":{"BARE":{"customer":{}},"JDKYHBWT1D4F8MFH63DBMEN8Y4":{"customer":` + sampleCustomer + `}}}`},
			},
			"jane@example.com", "",
		},
		"recipient of a shipment": {
			orderWith(noCustomer, `"fulfillments":[{"type":"SHIPMENT","shipment_details":{"recipient":{"email_address":"gift@example.com"}}}],`),
			nil, "", "",
		},
		"customer deleted": {sampleOrder, map[string]reply{"POST /v2/customers/bulk-retrieve": {body: `{"responses":{"JDKYHBWT1D4F8MFH63DBMEN8Y4":{"errors":[{"code":"NOT_FOUND"}]}}}`}}, "", ""},
		"cancelled after payment": {
			orderWith(`"state": "COMPLETED"`, `"state": "CANCELED"`), nil, "jane@example.com", "2026-03-03T20:25:05Z",
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *api { return shop(test.order, test.extra) }, func(t *testing.T, executor integrations.Executor, _ *api) {
				page := read(t, executor, "orders", "", past)
				if !page.GetComplete() || page.GetIssue().GetKind() != 0 {
					t.Fatalf("page = %v", page)
				}
				if test.email == "" {
					if len(page.GetOperations()) != 0 {
						t.Errorf("page = %v", page)
					}
					return
				}
				if order := orderOf(t, page); order.GetEmail() != test.email || order.GetCancelledAt() != test.at {
					t.Errorf("order = %v", order)
				}
			})
		})
	}
}

var refunded = map[string]reply{
	"GET /v2/payments/PAY1": {body: `{"payment":` + strings.Replace(samplePayment, `"source_type"`, `"refund_ids":["PAY1_R1","PAY1_R2"],"source_type"`, 1) + `}`},
	"GET /v2/refunds/PAY1_R1": {body: `{"refund":{"id":"PAY1_R1","status":"COMPLETED","amount_money":{"amount":500,"currency":"USD"},
		"created_at":"2026-03-05T10:00:00Z","updated_at":"2026-03-05T10:00:01Z","reason":"words typed"}}`},
	"GET /v2/refunds/PAY1_R2": {body: `{"refund":{"id":"PAY1_R2","status":"REJECTED","amount_money":{"amount":100,"currency":"USD"},
		"created_at":"2026-03-05T10:00:00Z"}}`},
}

func assertRefunded(t *testing.T, order *v1.Order) {
	t.Helper()
	want := &v1.OrderRefund{ExternalId: "PAY1_R1", OccurredAt: "2026-03-05T10:00:00Z", Total: "5.00"}
	if order.GetExternalId() != orderID || len(order.GetRefunds()) != 1 || !proto.Equal(order.GetRefunds()[0], want) ||
		order.GetUpdatedAt() != "2026-03-05T10:00:01Z" || order.GetTotal() != "18.00" {
		t.Errorf("order = %v", order)
	}
}

// returnOrder is the order Square makes for a refund.
const returnOrder = `{"id":"RET1","location_id":"057P5VYJ4A5X1","state":"COMPLETED","created_at":"2026-03-05T10:00:00Z",
	"updated_at":"2026-03-05T10:00:00Z","returns":[{"source_order_id":"` + orderID + `"}]}`

func TestARefundLaterOn(t *testing.T) {
	each(t, func() *api { return shop(returnOrder, refunded) }, func(t *testing.T, executor integrations.Executor, s *api) {
		s.routes["POST /v2/orders/batch-retrieve"] = reply{body: `{"orders":[` + sampleOrder + `]}`}
		assertRefunded(t, orderOf(t, read(t, executor, "orders", "", changes)))
		// A backfill reads the order itself.
		if page := read(t, executor, "orders", "", past); len(page.GetOperations()) != 0 {
			t.Errorf("page = %v", page)
		}
		s.routes["GET /v2/orders/RET1"] = reply{body: `{"order":` + returnOrder + `}`}
		s.routes["GET /v2/orders/"+orderID] = reply{body: `{"order":` + sampleOrder + `}`}
		items := resolve(t, executor, "order", "RET1").GetOperations().GetItems()
		if len(items) != 1 {
			t.Fatalf("items = %v", items)
		}
		assertRefunded(t, items[0].GetOrder())
		assertRefunded(t, resolve(t, executor, "payment", "PAY1").GetOperations().GetItems()[0].GetOrder())
	})
}

func TestOrdersOfManyLocationsAndPages(t *testing.T) {
	many := func() *api {
		s := plain()
		var locations []string
		for _, id := range "BACDEFGHIJKL" {
			locations = append(locations, `{"id":"L`+string(id)+`"}`)
		}
		s.routes["GET /v2/locations"] = reply{body: `{"locations":[` + strings.Join(locations, ",") + `]}`}
		s.answer = func(req *http.Request) (reply, bool) {
			if req.URL.Path != "/v2/orders/search" {
				return reply{}, false
			}
			body, _ := io.ReadAll(req.Body)
			switch {
			case strings.Contains(string(body), `"cursor":"expired"`):
				return reply{status: 400}, true
			case strings.Contains(string(body), `"LA"`) && !strings.Contains(string(body), `"cursor"`):
				return reply{body: `{"orders":[],"cursor":"more"}`}, true
			}
			return reply{body: `{}`}, true
		}
		return s
	}
	each(t, many, func(t *testing.T, executor integrations.Executor, s *api) {
		var checkpoint string
		var searched []string
		for i := 0; ; i++ {
			page := read(t, executor, "orders", checkpoint, changes)
			if page.GetIssue().GetKind() != 0 || i > 5 {
				t.Fatalf("page %d = %v", i, page)
			}
			var input struct {
				Locations []string `json:"location_ids"`
				Cursor    string
			}
			if err := json.Unmarshal([]byte(s.bodies[len(s.bodies)-1]), &input); err != nil {
				t.Fatal(err)
			}
			searched = append(searched, strings.Join(input.Locations, "")+":"+input.Cursor)
			if page.GetComplete() {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		if got := strings.Join(searched, " "); got != "LALBLCLDLELFLGLHLILJ: LALBLCLDLELFLGLHLILJ:more LKLL:" {
			t.Errorf("searched %s", got)
		}
		again := read(t, executor, "orders", `{"l":["LK","LL"],"c":"expired"}`, changes)
		if again.GetIssue().GetKind() != 0 || again.GetComplete() || string(again.GetCheckpoint()) != `{"l":["LA","LB","LC","LD","LE","LF","LG","LH","LI","LJ"]}` {
			t.Errorf("an expired cursor = %v %s", again, again.GetCheckpoint())
		}
	})
}

func TestAmountsOfOtherCurrencies(t *testing.T) {
	for currency, want := range map[string]string{"JPY": "1800", "KWD": "1.800", "GBP": "18.00"} {
		order := strings.ReplaceAll(sampleOrder, `"USD"`, `"`+currency+`"`)
		each(t, func() *api { return shop(order, nil) }, func(t *testing.T, executor integrations.Executor, _ *api) {
			if got := orderOf(t, read(t, executor, "orders", "", past)).GetTotal(); got != want {
				t.Errorf("%s = %s", currency, got)
			}
		})
	}
}

func TestAnUnknownCurrencyIsSkipped(t *testing.T) {
	order := strings.ReplaceAll(sampleOrder, `"USD"`, `"ZZZ"`)
	each(t, func() *api { return shop(order, nil) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		got := read(t, executor, "orders", "", past).GetOperations()
		if len(got) != 1 || got[0].GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE {
			t.Errorf("operations = %v", got)
		}
	})
}

func sign(url, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(url + body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	result, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signatureKey": key},
		Headers:  []*v1.CallbackHeader{{Name: "x-square-hmacsha256-signature", Values: [][]byte{[]byte(signature)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCallbacks(t *testing.T) {
	each(t, plain, func(t *testing.T, executor integrations.Executor, s *api) {
		send := func(body string) *v1.VerifyCallbackResponse { return deliver(t, executor, sign(address, body), body) }
		first := send(sampleWebhook).GetBusinessEvents().GetNotificationReferences()
		again := send(sampleWebhook).GetBusinessEvents().GetNotificationReferences()
		if len(first) != 1 || first[0].GetKind() != "payment" || first[0].GetId() != "PAY1" || string(first[0].GetFacts()) != merchantID ||
			first[0].GetDeliveryId() != "bc316346-6691-4243-88ed-6d651a0d0c47" || !proto.Equal(first[0], again[0]) {
			t.Fatalf("references = %v, %v", first, again)
		}
		event := func(kind, object string) string {
			return `{"merchant_id":"` + merchantID + `","type":"` + kind + `","event_id":"e1","data":{"id":"D1","object":{` + object + `}}}`
		}
		for _, test := range []struct{ body, kind, id string }{
			{event("order.created", `"order_created":{"order_id":"O1"}`), "order", "O1"},
			{event("order.updated", `"order_updated":{"order_id":"O2"}`), "order", "O2"},
			{event("payment.created", `"payment":{"id":"P1","status":"COMPLETED"}`), "payment", "P1"},
			{event("refund.updated", `"refund":{"id":"R1","payment_id":"P2","status":"COMPLETED"}`), "payment", "P2"},
		} {
			got := send(test.body).GetBusinessEvents().GetNotificationReferences()
			if len(got) != 1 || got[0].GetKind() != test.kind || got[0].GetId() != test.id {
				t.Errorf("%s = %v", test.body, got)
			}
		}
		for _, body := range []string{
			event("payment.updated", `"payment":{"id":"P1","status":"APPROVED"}`),
			event("refund.created", `"refund":{"payment_id":"P2","status":"PENDING"}`),
			event("refund.updated", `"refund":{"status":"COMPLETED"}`),
		} {
			if got := send(body).GetBusinessEvents(); got.GetOperations()[0].GetIgnore().GetReason() == "" || got.GetDeliveryId() != "e1" {
				t.Errorf("%s = %v", body, got)
			}
		}
		for name, test := range map[string]struct {
			signature, body string
			want            v1.CallbackOutcome
		}{
			"forged":        {sign(address, "other"), sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"other address": {sign("https://example.com/other", sampleWebhook), sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"no signature":  {"", sampleWebhook, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another event": {sign(address, event("customer.created", "")), event("customer.created", ""), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"no payment":    {sign(address, event("payment.updated", `"payment":{"status":"COMPLETED"}`)), event("payment.updated", `"payment":{"status":"COMPLETED"}`), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"not JSON":      {sign(address, "sale"), "sale", v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		} {
			if got := deliver(t, executor, test.signature, test.body); got.GetOutcome() != test.want {
				t.Errorf("%s = %v", name, got)
			}
		}
		if len(s.calls) != 0 {
			t.Errorf("a callback made calls: %v", s.calls)
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, kind, id string) *v1.ResolveNotificationResponse {
	t.Helper()
	result, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)},
		Reference: &v1.NotificationReference{Kind: kind, Id: id, DeliveryId: "e1", Facts: []byte(merchantID)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestResolving(t *testing.T) {
	each(t, plain, func(t *testing.T, executor integrations.Executor, _ *api) {
		live := resolve(t, executor, "payment", "PAY1").GetOperations().GetItems()[0].GetOrder()
		if !proto.Equal(live, orderOf(t, read(t, executor, "orders", "", past))) ||
			!proto.Equal(live, resolve(t, executor, "order", orderID).GetOperations().GetItems()[0].GetOrder()) {
			t.Errorf("order = %v", live)
		}
		if got := resolve(t, executor, "order", "missing"); got.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
			t.Errorf("missing = %v", got)
		}
		other, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
			Account:   &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)},
			Reference: &v1.NotificationReference{Kind: "order", Id: orderID, DeliveryId: "e1", Facts: []byte("OTHER")},
		})
		if err != nil || other.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
			t.Errorf("another seller = %v, %v", other, err)
		}
	})
	unpaid := map[string]reply{"GET /v2/payments/PAY1": {body: `{"payment":{"id":"PAY1","status":"CANCELED"}}`}}
	each(t, func() *api { return shop(sampleOrder, unpaid) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, "order", orderID).GetOperations().GetItems()[0].GetIgnore(); got.GetReason() == "" {
			t.Errorf("unpaid = %v", got)
		}
	})
	throttled := map[string]reply{"GET /v2/payments/PAY1": {status: 429}}
	each(t, func() *api { return shop(sampleOrder, throttled) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := resolve(t, executor, "order", orderID); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || got.GetResult() != nil {
			t.Errorf("throttled = %v", got)
		}
	})
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: square.ID, SettingsVersion: 1, Id: merchantID, Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

const hooks = "/v2/webhooks/subscriptions"

func changed(s *api) string {
	var calls []string
	for _, call := range s.calls {
		if strings.Contains(call, hooks) {
			calls = append(calls, strings.Replace(call, hooks, "", 1))
		}
	}
	s.calls = nil
	return strings.Join(calls, ";")
}

func TestSubscription(t *testing.T) {
	created := map[string]reply{
		"GET " + hooks:  {body: `{}`},
		"POST " + hooks: {body: `{"subscription":{"id":"wbhk_new","signature_key":"` + key + `"}}`},
	}
	each(t, func() *api { return shop(sampleOrder, created) }, func(t *testing.T, executor integrations.Executor, s *api) {
		got := subscribe(t, executor, true)
		if got.GetIssue().GetKind() != 0 || got.GetVerificationSettings()["signatureKey"] != key {
			t.Fatalf("response = %v", got)
		}
		body := s.bodies[len(s.bodies)-1]
		for _, part := range []string{`"notification_url":"` + address + `"`, `"refund.updated"`, `"payment.updated"`, `"enabled":true`, `"idempotency_key"`} {
			if !strings.Contains(body, part) {
				t.Errorf("body = %s", body)
			}
		}
		if calls := changed(s); calls != "GET ;POST " {
			t.Errorf("calls = %s", calls)
		}
	})
	existing := map[string]reply{
		"GET " + hooks: {body: `{"subscriptions":[{"id":"wbhk_1","enabled":false,"notification_url":"` + address + `"},
			{"id":"wbhk_2","notification_url":"` + address + `"},{"id":"wbhk_3","notification_url":"https://example.com/other"}]}`},
		"GET " + hooks + "/wbhk_1":    {body: `{"subscription":{"id":"wbhk_1","signature_key":"` + key + `"}}`},
		"PUT " + hooks + "/wbhk_1":    {body: `{}`},
		"DELETE " + hooks + "/wbhk_1": {body: `{}`},
		"DELETE " + hooks + "/wbhk_2": {body: `{}`},
	}
	each(t, func() *api { return shop(sampleOrder, existing) }, func(t *testing.T, executor integrations.Executor, s *api) {
		if got := subscribe(t, executor, true); got.GetVerificationSettings()["signatureKey"] != key {
			t.Fatalf("response = %v", got)
		}
		if calls := changed(s); calls != "GET ;GET /wbhk_1;PUT /wbhk_1;DELETE /wbhk_2" {
			t.Errorf("calls = %s", calls)
		}
		if got := subscribe(t, executor, false); got.GetIssue().GetKind() != 0 {
			t.Fatal(got)
		}
		if calls := changed(s); calls != "GET ;DELETE /wbhk_2;DELETE /wbhk_1" {
			t.Errorf("calls = %s", calls)
		}
	})
	kept := maps.Clone(existing)
	kept["DELETE "+hooks+"/wbhk_2"] = reply{status: 400}
	each(t, func() *api { return shop(sampleOrder, kept) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		got := subscribe(t, executor, true)
		if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || got.GetVerificationSettings()["signatureKey"] != key {
			t.Errorf("the key beside a webhook that stays: %v", got)
		}
	})
	refused := map[string]reply{"GET " + hooks: {body: `{}`}, "POST " + hooks: {status: 400, body: `{"errors":[{"detail":"secret detail"}]}`}}
	each(t, func() *api { return shop(sampleOrder, refused) }, func(t *testing.T, executor integrations.Executor, _ *api) {
		if got := subscribe(t, executor, true); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Error(got)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(square.New(&http.Client{Transport: plain()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, square.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: square.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != merchantID {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

// An exchange returns the 18.00 order and sells a 25.00 item, for which 7.00 are paid or not.
func exchange(net string) *api {
	order := `{"id":"EX1","customer_id":"JDKYHBWT1D4F8MFH63DBMEN8Y4","state":"COMPLETED","created_at":"2026-03-05T10:00:00Z",
		"updated_at":"2026-03-05T10:00:00Z","total_money":{"amount":2500,"currency":"USD"},
		"net_amounts":{"total_money":{"amount":` + net + `,"currency":"USD"}},
		"line_items":[{"name":"Grinder","item_type":"ITEM","quantity":"1","catalog_object_id":"V","base_price_money":{"amount":2500,"currency":"USD"}}],
		"tenders":[{"id":"PAY2","type":"CARD","payment_id":"PAY2","created_at":"2026-03-05T10:00:00Z"}],
		"returns":[{"source_order_id":"` + orderID + `"}]}`
	return shop(order, map[string]reply{
		"GET /v2/payments/PAY2": {body: `{"payment":{"id":"PAY2","status":"COMPLETED","order_id":"EX1","created_at":"2026-03-05T10:00:00Z"}}`},
	})
}

func TestAnExchange(t *testing.T) {
	each(t, func() *api { return exchange("700") }, func(t *testing.T, executor integrations.Executor, _ *api) {
		operations := read(t, executor, "orders", "", changes).GetOperations()
		if len(operations) != 2 {
			t.Fatalf("operations = %v", operations)
		}
		sold, source := operations[0].GetEvent().GetOrder(), operations[1].GetEvent().GetOrder()
		if sold.GetExternalId() != "EX1" || sold.GetTotal() != "7.00" || len(sold.GetLines()) != 0 || source.GetTotal() != "18.00" {
			t.Errorf("operations = %v", operations)
		}
	})
	for _, net := range []string{"0", "-600"} {
		each(t, func() *api { return exchange(net) }, func(t *testing.T, executor integrations.Executor, s *api) {
			if order := orderOf(t, read(t, executor, "orders", "", changes)); order.GetExternalId() != orderID {
				t.Errorf("net %s: %v", net, order)
			}
			if slices.Contains(s.calls, "GET /v2/payments/PAY2") {
				t.Errorf("calls = %v", s.calls)
			}
		})
	}
}

func TestAPageReadsEachRecordOnce(t *testing.T) {
	var returns, sold []string
	for i := range 10 {
		n := strconv.Itoa(i)
		returns = append(returns, `{"id":"R`+n+`","returns":[{"source_order_id":"S`+n+`"}]}`)
		sold = append(sold, strings.ReplaceAll(sampleOrder, orderID, "S"+n))
	}
	many := map[string]reply{"POST /v2/orders/batch-retrieve": {body: `{"orders":[` + strings.Join(sold, ",") + `]}`}}
	each(t, func() *api { return shop(strings.Join(returns, ","), many) }, func(t *testing.T, executor integrations.Executor, s *api) {
		page := read(t, executor, "orders", "", changes)
		if len(page.GetOperations()) != 10 {
			t.Fatalf("page = %v", page)
		}
		// The account, the locations, the search, the orders, one payment and the buyers.
		if len(s.calls) != 6 {
			t.Errorf("calls = %v", s.calls)
		}
		if !strings.Contains(s.bodies[2], `"limit":10`) {
			t.Errorf("search = %s", s.bodies[2])
		}
	})
}

func TestABuyerSquareHasNotAddedYet(t *testing.T) {
	anonymous := strings.Replace(sampleOrder, `"customer_id": "JDKYHBWT1D4F8MFH63DBMEN8Y4",`, "", 1)
	for name, test := range map[string]struct {
		age   time.Duration
		issue v1.IssueKind
	}{
		"just paid":    {time.Minute, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"paid earlier": {time.Hour, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			payment := `{"payment":{"id":"PAY1","status":"COMPLETED","order_id":"` + orderID + `","created_at":"` +
				time.Now().Add(-test.age).UTC().Format(time.RFC3339) + `"}}`
			routes := map[string]reply{"GET /v2/payments/PAY1": {body: payment}}
			each(t, func() *api { return shop(anonymous, routes) }, func(t *testing.T, executor integrations.Executor, _ *api) {
				got := resolve(t, executor, "payment", "PAY1")
				if got.GetIssue().GetKind() != test.issue || (test.issue == 0 && got.GetOperations().GetItems()[0].GetIgnore().GetReason() == "") {
					t.Errorf("resolve = %v", got)
				}
			})
		})
	}
}

// Square leaves an empty list out, so an answer with neither records nor a cursor ends the read.
func TestAnEmptyListIsLeftOut(t *testing.T) {
	empty := func() *api {
		return shop(sampleOrder, map[string]reply{"GET /v2/customers": {body: `{}`}, "POST /v2/orders/search": {body: `{}`}})
	}
	each(t, empty, func(t *testing.T, executor integrations.Executor, _ *api) {
		for stream, window := range map[string]*v1.ImportReadWindow{"customers": nil, "orders": past} {
			if page := read(t, executor, stream, "", window); !page.GetComplete() || page.GetIssue() != nil || len(page.GetOperations()) != 0 {
				t.Errorf("%s: page = %v", stream, page)
			}
		}
	})
}
