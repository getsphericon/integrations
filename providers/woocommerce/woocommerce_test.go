package woocommerce_test

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/woocommerce"
	"google.golang.org/protobuf/proto"
)

// sampleOrder is the order the REST API's documentation retrieves.
//
//go:embed testdata/order.json
var sampleOrder string

const (
	secret  = "a-long-webhook-secret"
	address = "https://example.com/hook"
)

var credentials = map[string]string{"storeUrl": "https://example.com/shop", "consumerKey": "ck_example", "consumerSecret": "cs_example"}

type reply struct {
	status  int
	body    string
	media   string
	total   string
	failure error
}

// shop answers "METHOD /path" below the API and keeps what it was asked.
type shop struct {
	answer  func(req *http.Request) reply
	calls   []string
	queries []string
	bodies  []string
}

func (s *shop) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, sent := req.BasicAuth()
	index := strings.HasSuffix(req.URL.Path, "/wp-json/")
	if req.URL.Scheme != "https" || req.URL.Host != "example.com" || (index && sent) || (!index && (user != "ck_example" || password != "cs_example")) ||
		strings.Contains(req.URL.RawQuery, "consumer_") {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/shop/wp-json/wc/v3"))
	s.queries = append(s.queries, req.URL.RawQuery)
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
	if r.total == "" {
		// A list that fits one page, unless a test says otherwise.
		var rows []any
		_ = json.Unmarshal([]byte(r.body), &rows)
		r.total = strconv.Itoa(len(rows))
	}
	if r.media == "" {
		r.media = "application/json; charset=UTF-8"
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Content-Type": {r.media}, "Location": {"https://elsewhere.example.com/"}, "X-Wp-Total": {r.total}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func fixed(r reply) func(*http.Request) reply { return func(*http.Request) reply { return r } }

// each runs a test against the adapter embedded and over gRPC, with a store of its own.
func each(t *testing.T, answer func(*http.Request) reply, run func(t *testing.T, executor integrations.Executor, s *shop)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &shop{answer: answer}
			registry := executor.NewRegistry()
			if err := registry.Register(woocommerce.New(&http.Client{Transport: s})); err != nil {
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
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestOneStoreTypedTwoWaysIsOneAccount(t *testing.T) {
	answer := fixed(reply{body: `[]`})
	each(t, answer, func(t *testing.T, executor integrations.Executor, _ *shop) {
		for _, typed := range []string{"example.com/shop", " HTTPS://Example.COM.:443/shop/ ", "https://example.com/shop/wp-admin/admin.php?page=wc-settings", "https://example.com//shop/wp-json/wc/v3"} {
			values := map[string]string{"storeUrl": typed, "consumerKey": "ck_example", "consumerSecret": "cs_example"}
			if report := check(t, executor, values); report.GetAccountId() != "example.com/shop" || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("%q: %v", typed, report)
			}
		}
		for _, typed := range []string{"", "http://example.com", "https://user@example.com", "https://example.com:8443", "https://localhost", "https://[::1]"} {
			values := map[string]string{"storeUrl": typed, "consumerKey": "ck_example", "consumerSecret": "cs_example"}
			if report := check(t, executor, values); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || report.GetAccountId() != "" {
				t.Errorf("%q: %v", typed, report)
			}
		}
	})
}

func TestWhatACheckMakesOfAnAnswer(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"refused key":      {reply{status: 401, body: `{"code":"woocommerce_rest_cannot_view"}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no permission":    {reply{status: 403, body: `{"code":"woocommerce_rest_cannot_view"}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":        {reply{status: 429, body: `slow down`, media: "text/plain"}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"redirect":         {reply{status: 301}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"no WooCommerce":   {reply{status: 404, body: `{"code":"rest_no_route"}`}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"server error":     {reply{status: 500, body: `{"code":"internal_server_error"}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"maintenance page": {reply{body: `<html>Back soon</html>`, media: "text/html"}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"firewall page":    {reply{status: 403, body: `<html>Blocked</html>`, media: "text/html"}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"broken JSON":      {reply{body: `<br />Warning[]`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"no answer":        {reply{failure: io.ErrUnexpectedEOF}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, s *shop) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.want || report.GetAccountId() != "" {
					t.Errorf("report = %v after %v", report, s.calls)
				}
				page := read(t, executor, "customers", "", nil)
				if page.GetIssue().GetKind() != test.want || page.GetComplete() || len(page.GetOperations()) != 0 {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestAStreamWithoutPermissionIsNamed(t *testing.T) {
	each(t, func(req *http.Request) reply {
		if strings.HasSuffix(req.URL.Path, "/customers") {
			return reply{status: 403, body: `{"code":"woocommerce_rest_cannot_view"}`}
		}
		return reply{body: `[]`}
	}, func(t *testing.T, executor integrations.Executor, _ *shop) {
		report := check(t, executor, credentials)
		streams := report.GetImportStreams()
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(streams) != 2 ||
			streams[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || streams[1].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("report = %v", report)
		}
	})
}

func TestTheDefaultClientRefusesAPrivateAddress(t *testing.T) {
	reached := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer server.Close()
	registry := executor.NewRegistry()
	if err := registry.Register(woocommerce.New(nil)); err != nil {
		t.Fatal(err)
	}
	for _, store := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		report := check(t, registry, map[string]string{"storeUrl": store, "consumerKey": "ck_example", "consumerSecret": "cs_example"})
		if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || reached {
			t.Errorf("%s: %v", store, report)
		}
	}
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// customerList answers pages of the customers with these ids, as WooCommerce pages them by offset.
func customerList(ids *[]int) func(*http.Request) reply {
	return func(req *http.Request) reply {
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(req.URL.Query().Get("per_page"))
		var rows []string
		for i := offset; i < min(offset+limit, len(*ids)); i++ {
			id := strconv.Itoa((*ids)[i])
			rows = append(rows, `{"id":`+id+`,"email":"c`+id+`@example.com","first_name":"","last_name":"","billing":{"first_name":"John","last_name":"Doe","phone":"+1 (415) 555-0100"}}`)
		}
		return reply{body: "[" + strings.Join(rows, ",") + "]", total: strconv.Itoa(len(*ids))}
	}
}

func TestNoCustomerIsSkippedWhenOthersAreDeletedDuringTheRead(t *testing.T) {
	var ids []int
	answer := func(req *http.Request) reply { return customerList(&ids)(req) }
	each(t, answer, func(t *testing.T, executor integrations.Executor, s *shop) {
		ids = nil
		for id := 1; id <= 130; id++ {
			ids = append(ids, id)
		}
		seen := map[string]int{}
		var checkpoint string
		for i := 0; ; i++ {
			page := read(t, executor, "customers", checkpoint, nil)
			if page.GetIssue().GetKind() != 0 || i > 20 {
				t.Fatalf("page %d = %v", i, page)
			}
			for _, operation := range page.GetOperations() {
				customer := operation.GetCustomer()
				seen[customer.GetExternalId()]++
				if customer.GetFirstName() != "John" || customer.GetPhone() != "+14155550100" || customer.GetEmailSubscription() != nil {
					t.Fatalf("customer = %v", customer)
				}
			}
			if i == 0 {
				ids = ids[10:] // Ten read customers go, and ten unread ones move onto read places.
			}
			if page.GetComplete() {
				break
			}
			checkpoint = string(page.GetCheckpoint())
		}
		for id := 1; id <= 130; id++ {
			if seen[strconv.Itoa(id)] != 1 {
				t.Errorf("customer %d was read %d times", id, seen[strconv.Itoa(id)])
			}
		}
		if query := s.queries[0]; !strings.Contains(query, "orderby=id") || !strings.Contains(query, "order=asc") || strings.Contains(query, "offset") {
			t.Errorf("query = %s", query)
		}
	})
}

// readAll reads the customers to the end and counts how often each was read.
func readAll(t *testing.T, executor integrations.Executor) map[string]int {
	t.Helper()
	seen := map[string]int{}
	var checkpoint string
	for range 20 {
		page := read(t, executor, "customers", checkpoint, nil)
		if page.GetIssue().GetKind() != 0 {
			t.Fatalf("page = %v", page)
		}
		for _, operation := range page.GetOperations() {
			seen[operation.GetCustomer().GetExternalId()]++
		}
		if page.GetComplete() {
			return seen
		}
		checkpoint = string(page.GetCheckpoint())
	}
	t.Fatal("the read does not end")
	return nil
}

func TestARowLeftOutOfAPageDoesNotEndTheRead(t *testing.T) {
	var ids []int
	for id := 1; id <= 130; id++ {
		ids = append(ids, id)
	}
	// As WooCommerce does after it applied the limit; 50 is the last row of the first page.
	hidden := map[string]bool{`"id":20,`: true, `"id":50,`: true}
	each(t, func(req *http.Request) reply {
		page := customerList(&ids)(req)
		var rows []json.RawMessage
		_ = json.Unmarshal([]byte(page.body), &rows)
		rows = slices.DeleteFunc(rows, func(row json.RawMessage) bool {
			for part := range hidden {
				if strings.Contains(string(row), part) {
					return true
				}
			}
			return false
		})
		body, _ := json.Marshal(rows)
		page.body = string(body)
		return page
	}, func(t *testing.T, executor integrations.Executor, _ *shop) {
		if seen := readAll(t, executor); len(seen) != 128 {
			t.Errorf("read %d customers, want 128", len(seen))
		}
	})
}

func TestAStoreThatIgnoresTheOffsetEndsInAnError(t *testing.T) {
	var ids []int
	for id := 1; id <= 80; id++ {
		ids = append(ids, id)
	}
	each(t, func(req *http.Request) reply {
		ignored := req.Clone(req.Context())
		query := ignored.URL.Query()
		query.Del("offset")
		ignored.URL.RawQuery = query.Encode()
		return customerList(&ids)(ignored)
	}, func(t *testing.T, executor integrations.Executor, _ *shop) {
		first := read(t, executor, "customers", "", nil)
		_, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, StreamId: "customers", SyncMode: "all",
			Checkpoint: first.GetCheckpoint(),
		})
		if err == nil {
			t.Error("the same rows were taken for the rest of the list")
		}
	})
}

func TestTheAddressTheSiteGivesItself(t *testing.T) {
	const setup = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	for name, test := range map[string]struct {
		index reply
		want  v1.IssueKind
	}{
		"the same":               {reply{body: `{"url":"https://example.com/shop","home":"https://example.com/shop"}`}, 0},
		"behind a proxy":         {reply{body: `{"url":"http://example.com:80/shop/","home":"http://Example.com/shop"}`}, 0},
		"WordPress apart":        {reply{body: `{"url":"https://example.com/shop","home":"https://front.example.com"}`}, 0},
		"the site apart":         {reply{body: `{"url":"https://example.com/shop/wp","home":"https://example.com/shop"}`}, 0},
		"with www":               {reply{body: `{"url":"https://www.example.com/shop","home":"https://www.example.com/shop"}`}, setup},
		"a closed index":         {reply{status: 401, body: `{"code":"rest_login_required"}`}, 0},
		"an index of its own":    {reply{body: `[]`}, 0},
		"an index not answering": {reply{status: 503, body: `{}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if strings.HasSuffix(req.URL.Path, "/wp-json/") {
					return test.index
				}
				return reply{body: `[]`}
			}, func(t *testing.T, executor integrations.Executor, _ *shop) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.want || (test.want == 0) != (report.GetAccountId() == "example.com/shop") {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func order(change func(map[string]any)) string {
	var value map[string]any
	if err := json.Unmarshal([]byte(sampleOrder), &value); err != nil {
		panic(err)
	}
	change(value)
	out, _ := json.Marshal(value)
	return string(out)
}

func set(name string, value any) func(map[string]any) {
	return func(o map[string]any) { o[name] = value }
}

func TestPastOrders(t *testing.T) {
	rows := "[" + strings.Join([]string{
		sampleOrder,
		order(func(o map[string]any) { o["id"] = 728; o["date_paid_gmt"] = nil }),
		order(func(o map[string]any) { o["id"] = 729; o["status"] = "trash" }),
		order(func(o map[string]any) { o["id"] = 730; o["date_paid_gmt"] = "2026-12-02T00:00:00" }),
	}, ",") + "]"
	each(t, fixed(reply{body: rows}), func(t *testing.T, executor integrations.Executor, s *shop) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T10:00:00.5Z"})
		if !page.GetComplete() || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		assertSample(t, page.GetOperations()[0].GetEvent().GetOrder())
		for _, part := range []string{"before=2026-12-01T10%3A00%3A01", "dates_are_gmt=true", "status=any"} {
			if !strings.Contains(s.queries[0], part) {
				t.Errorf("query %s lacks %s", s.queries[0], part)
			}
		}
		read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		for _, part := range []string{"modified_after=2026-12-01T09%3A59%3A59", "modified_before=2026-12-01T11%3A00%3A01", "dates_are_gmt=true"} {
			if !strings.Contains(s.queries[1], part) {
				t.Errorf("query %s lacks %s", s.queries[1], part)
			}
		}
		if page := read(t, executor, "orders", "", nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("unbounded read = %v", page)
		}
	})
}

func assertSample(t *testing.T, o *v1.Order) {
	t.Helper()
	lines := o.GetLines()
	if o.GetExternalId() != "727" || o.GetOccurredAt() != "2017-03-22T19:28:08Z" || o.GetCurrency() != "USD" || o.GetTotal() != "29.35" ||
		o.GetEmail() != "john.doe@example.com" || len(lines) != 2 ||
		lines[0].GetProductId() != "93" || lines[0].GetVariantId() != "" || lines[0].GetQuantity() != "2" || o.GetUpdatedAt() != "2017-03-22T19:28:08Z" || lines[0].GetUnitPrice() != "3.00" ||
		lines[1].GetProductId() != "22" || lines[1].GetVariantId() != "23" || lines[1].GetSku() != "" || lines[1].GetUnitPrice() != "12.00" {
		t.Errorf("order = %v", o)
	}
}

func deliver(t *testing.T, executor integrations.Executor, key, topic, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(body))
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "x-wc-webhook-signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "x-wc-webhook-topic", Values: [][]byte{[]byte(topic)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestAPaidOrderDelivery(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		first := deliver(t, executor, secret, "order.created", sampleOrder).GetBusinessEvents()
		assertSample(t, first.GetOperations()[0].GetOrder())
		again := deliver(t, executor, secret, "order.updated", order(set("status", "completed"))).GetBusinessEvents()
		if first.GetDeliveryId() == "" || again.GetDeliveryId() != first.GetDeliveryId() ||
			again.GetOperations()[0].GetOrder().String() != first.GetOperations()[0].GetOrder().String() {
			t.Errorf("the same snapshot is another delivery: %v, %v", first, again)
		}
		collected := order(func(o map[string]any) { o["payment_method"] = "cod"; o["status"] = "completed" })
		assertSample(t, deliver(t, executor, secret, "order.updated", collected).GetBusinessEvents().GetOperations()[0].GetOrder())
		for name, test := range map[string]struct {
			key, topic, body string
			want             v1.CallbackOutcome
		}{
			"forged":         {"another-secret-value", "order.created", sampleOrder, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"ping":           {"another-secret-value", "", "webhook_id=12", v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"unpaid":         {secret, "order.created", order(set("date_paid_gmt", nil)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"failed":         {secret, "order.updated", order(set("status", "failed")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"trashed":        {secret, "order.updated", order(set("status", "trash")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"cash to come":   {secret, "order.created", order(set("payment_method", "cod")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"another topic":  {secret, "product.updated", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
			"not JSON":       {secret, "order.created", `{`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"not an order":   {secret, "order.created", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"negative total": {secret, "order.created", order(set("total", "-1.00")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		} {
			if got := deliver(t, executor, test.key, test.topic, test.body); got.GetOutcome() != test.want || got.GetBusinessEvents() != nil {
				t.Errorf("%s = %v", name, got)
			}
		}
	})
}

func refunds(values ...map[string]any) func(map[string]any) {
	return func(o map[string]any) { o["refunds"] = values }
}

// An order reads the same through a webhook and the import, with its refunds and its cancellation.
func TestAnOrderAsItStandsNow(t *testing.T) {
	const changed = "2017-04-01T08:00:00"
	stand := func(status string, more ...func(map[string]any)) string {
		return order(func(o map[string]any) {
			o["status"], o["date_modified_gmt"] = status, changed
			for _, change := range more {
				change(o)
			}
		})
	}
	returned := refunds(
		map[string]any{"id": 731, "reason": "", "total": "-4.35"},
		map[string]any{"id": 730, "reason": "", "total": "-10.00"},
		map[string]any{"id": 732, "reason": "restocked", "total": "-0.00"},
	)
	cashLater := func(o map[string]any) { o["payment_method"], o["date_completed_gmt"] = "cod", "2017-03-25T10:00:00" }
	for name, test := range map[string]struct {
		body      string
		cancelled bool
		refunds   []string
	}{
		"partly refunded":        {stand("completed", returned), false, []string{"730 10.00", "731 4.35"}},
		"refunded":               {stand("refunded", returned), false, []string{"730 10.00", "731 4.35"}},
		"cancelled":              {stand("cancelled"), true, nil},
		"cash refunded":          {stand("refunded", returned, cashLater), false, []string{"730 10.00", "731 4.35"}},
		"cash taken then undone": {stand("processing", cashLater), false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if strings.HasSuffix(req.URL.Path, "/orders/727/refunds") {
					return reply{body: `[{"id":730,"date_created_gmt":"2017-03-28T09:00:00"},{"id":731,"date_created_gmt":"2017-03-29T09:00:00"}]`}
				}
				return reply{body: "[" + test.body + "]"}
			}, func(t *testing.T, executor integrations.Executor, s *shop) {
				page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"})
				delivery := deliver(t, executor, secret, "order.updated", test.body).GetBusinessEvents()
				if len(page.GetOperations()) != 1 || len(delivery.GetOperations()) != 1 {
					t.Fatalf("page = %v, delivery = %v", page, delivery)
				}
				got := delivery.GetOperations()[0].GetOrder()
				// Only the import reads when a refund was made.
				imported := proto.CloneOf(page.GetOperations()[0].GetEvent().GetOrder())
				for i, at := range []string{"2017-03-28T09:00:00Z", "2017-03-29T09:00:00Z"}[:len(imported.GetRefunds())] {
					if imported.GetRefunds()[i].GetOccurredAt() != at {
						t.Errorf("imported refunds = %v", imported.GetRefunds())
					}
					imported.GetRefunds()[i].OccurredAt = imported.GetUpdatedAt()
				}
				if !proto.Equal(got, imported) {
					t.Errorf("imported %v, delivered %v", page, got)
				}
				const at = "2017-04-01T08:00:00Z"
				if got.GetTotal() != "29.35" || got.GetUpdatedAt() != at || got.GetOccurredAt() != "2017-03-22T19:28:08Z" ||
					(got.GetCancelledAt() == at) != test.cancelled || (got.GetCancelledAt() == "") == test.cancelled {
					t.Errorf("order = %v", got)
				}
				var listed []string
				for _, refund := range got.GetRefunds() {
					listed = append(listed, refund.GetExternalId()+" "+refund.GetTotal())
					if refund.GetOccurredAt() != at {
						t.Errorf("refund = %v", refund)
					}
				}
				if !slices.Equal(listed, test.refunds) {
					t.Errorf("refunds = %v", listed)
				}
				if !strings.Contains(s.queries[0], "refunds") || !strings.Contains(s.queries[0], "date_completed_gmt") {
					t.Errorf("query = %s", s.queries[0])
				}
			})
		})
	}
}

// Every change of the snapshot is a delivery of its own, so that a caller that drops repeats keeps it.
func TestEachSnapshotIsItsOwnDelivery(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		seen := map[string]bool{}
		for _, body := range []string{
			sampleOrder,
			order(refunds(map[string]any{"id": 730, "total": "-10.00"})),
			order(refunds(map[string]any{"id": 730, "total": "-10.00"}, map[string]any{"id": 731, "total": "-1.00"})),
			order(set("status", "cancelled")),
			order(set("total", "30.00")),
		} {
			id := deliver(t, executor, secret, "order.updated", body).GetBusinessEvents().GetDeliveryId()
			if id == "" || seen[id] {
				t.Errorf("delivery id %q of %s", id, body)
			}
			seen[id] = true
		}
	})
}

func TestAnOrderTheImportCannotReturnIsNamed(t *testing.T) {
	const (
		invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
		unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	)
	tests := []struct {
		body string
		want v1.SkippedRecordReason
	}{
		{order(set("currency", "POINTS")), unrepresentable},
		{order(set("currency", "")), invalid},
		{order(set("total", "-1.00")), unrepresentable},
		{order(set("total", "")), invalid},
		{order(set("date_modified_gmt", nil)), invalid},
		{order(set("date_paid_gmt", "yesterday")), invalid},
		{order(refunds(map[string]any{"id": 730})), invalid},
	}
	// An unpaid order is not the stream's, however broken.
	rows := []string{order(func(o map[string]any) { o["date_paid_gmt"], o["currency"] = nil, "POINTS" })}
	for i, test := range tests {
		var value map[string]any
		_ = json.Unmarshal([]byte(test.body), &value)
		value["id"] = i + 1
		body, _ := json.Marshal(value)
		rows = append(rows, string(body))
	}
	each(t, fixed(reply{body: "[" + strings.Join(rows[1:], ",") + "," + rows[0] + "]"}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"})
		if len(page.GetOperations()) != len(tests) {
			t.Fatalf("page = %v", page)
		}
		for i, operation := range page.GetOperations() {
			if got := operation.GetSkipped(); got.GetExternalId() != strconv.Itoa(i+1) || got.GetReason() != tests[i].want {
				t.Errorf("row %d = %v", i+1, operation)
			}
		}
	})
}

func TestUnitPrice(t *testing.T) {
	for name, test := range map[string]struct {
		taxed    bool
		quantity any
		subtotal string
		want     string
	}{
		"discounts aside":  {false, 2, "6.00", "3.00"},
		"with tax":         {true, 2, "6.00", "3.50"},
		"does not divide":  {false, 3, "10.00", "3.333333"},
		"no decimals":      {false, 2, "5", "2.5"},
		"a part of a unit": {false, 0.5, "6.00", "12.00"},
		"nothing":          {false, 0, "6.00", ""},
	} {
		each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
			body := order(func(o map[string]any) {
				o["prices_include_tax"] = test.taxed
				o["line_items"] = []any{map[string]any{"quantity": test.quantity, "subtotal": test.subtotal, "subtotal_tax": "1.00", "sku": nil}}
			})
			lines := deliver(t, executor, secret, "order.created", body).GetBusinessEvents().GetOperations()[0].GetOrder().GetLines()
			if (test.want == "") != (len(lines) == 0) || (len(lines) == 1 && lines[0].GetUnitPrice() != test.want) {
				t.Errorf("%s: lines = %v", name, lines)
			}
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) v1.IssueKind {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
		VerificationSettings: map[string]string{"webhookSecret": secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetIssue().GetKind()
}

func webhooks(list string, write reply) func(*http.Request) reply {
	return func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: list}
		}
		return write
	}
}

func TestSubscription(t *testing.T) {
	const present = `[{"id":1,"topic":"order.created","delivery_url":"` + address + `","status":"disabled"},
		{"id":2,"topic":"order.created","delivery_url":"` + address + `"},
		{"id":3,"topic":"order.updated","delivery_url":"https://other.example.com/hook"}]`
	for name, test := range map[string]struct {
		list   string
		active bool
		calls  []string
	}{
		"first":    {`[]`, true, []string{"GET /webhooks", "POST /webhooks", "POST /webhooks"}},
		"again":    {present, true, []string{"GET /webhooks", "PUT /webhooks/1", "POST /webhooks", "DELETE /webhooks/2"}},
		"released": {present, false, []string{"GET /webhooks", "DELETE /webhooks/2", "DELETE /webhooks/1"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, webhooks(test.list, reply{status: 201, body: `{"id":9}`}), func(t *testing.T, executor integrations.Executor, s *shop) {
				if name != "first" {
					s.answer = webhooks(test.list, reply{body: `{"id":1}`})
				}
				if issue := subscribe(t, executor, test.active); issue != 0 || !slices.Equal(s.calls, test.calls) {
					t.Errorf("issue = %v, calls = %v", issue, s.calls)
				}
				if name == "first" && (!strings.Contains(s.bodies[0], `"secret":"`+secret+`"`) || !strings.Contains(s.bodies[0], `"topic":"order.created"`) ||
					!strings.Contains(s.bodies[1], `"topic":"order.updated"`) || !strings.Contains(s.bodies[1], `"delivery_url":"`+address+`"`)) {
					t.Errorf("bodies = %v", s.bodies)
				}
			})
		})
	}
	each(t, webhooks(`[]`, reply{status: 401, body: `{"code":"woocommerce_rest_authentication_error"}`}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		if issue := subscribe(t, executor, true); issue != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("read-only key: %v", issue)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(woocommerce.New(&http.Client{Transport: &shop{answer: fixed(reply{body: `[]`})}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, woocommerce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != "example.com/shop" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

// A line the contract cannot hold is left out, and its order stays.
func TestALineWithoutAPriceIsLeftOut(t *testing.T) {
	body := order(set("line_items", []any{
		map[string]any{"name": "free of a subtotal", "quantity": 1},
		map[string]any{"name": "a credit", "quantity": 1, "subtotal": "-1.00"},
		map[string]any{"name": "kept", "quantity": 1, "subtotal": "6.00"},
	}))
	each(t, fixed(reply{body: "[" + body + "]"}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"})
		delivery := deliver(t, executor, secret, "order.updated", body).GetBusinessEvents()
		for _, got := range []*v1.Order{page.GetOperations()[0].GetEvent().GetOrder(), delivery.GetOperations()[0].GetOrder()} {
			if len(got.GetLines()) != 1 || got.GetLines()[0].GetName() != "kept" {
				t.Errorf("lines = %v", got.GetLines())
			}
		}
	})
}

func TestAPageNamesWhatItCannotReadOfARefund(t *testing.T) {
	body := "[" + order(refunds(map[string]any{"id": 730, "total": "-1.00"})) + "]"
	for name, test := range map[string]struct {
		refunds reply
		check   func(*v1.ReadImportPageResponse) bool
	}{
		"throttled": {reply{status: 429, body: `{}`}, func(page *v1.ReadImportPageResponse) bool {
			return page.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED && len(page.GetOperations()) == 0
		}},
		"undated": {reply{body: `[{"id":730}]`}, func(page *v1.ReadImportPageResponse) bool {
			return page.GetOperations()[0].GetSkipped().GetReason() == v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
		}},
		"deleted since": {reply{body: `[]`}, func(page *v1.ReadImportPageResponse) bool {
			return page.GetOperations()[0].GetEvent().GetOrder().GetRefunds()[0].GetOccurredAt() == "2017-03-22T19:28:08Z"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if strings.HasSuffix(req.URL.Path, "/refunds") {
					return test.refunds
				}
				return reply{body: body}
			}, func(t *testing.T, executor integrations.Executor, _ *shop) {
				page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"})
				if !test.check(page) {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}

func TestAnAnswerThatIsNoListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`[]`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: test.body}), func(t *testing.T, executor integrations.Executor, _ *shop) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != test.want {
					t.Errorf("check = %v", report)
				}
				page := read(t, executor, "customers", "", nil)
				if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
					t.Errorf("page = %v", page)
				}
			})
		})
	}
}
