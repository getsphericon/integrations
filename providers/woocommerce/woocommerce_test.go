package woocommerce_test

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/woocommerce"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

// sampleOrder is the order the REST API's documentation retrieves.
//
//go:embed testdata/order.json
var sampleOrder string

const (
	secret  = "a-long-webhook-secret"
	address = "https://example.com/hook"
)

var (
	credentials = credentialsOf("https://example.com/shop")
	// pastOrders is the window of a Backfill that the sample order is in.
	pastOrders = &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func credentialsOf(store string) map[string]string {
	return map[string]string{"storeUrl": store, "consumerKey": "ck_example", "consumerSecret": "cs_example"}
}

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
	queries []url.Values
	bodies  []string
}

func (s *shop) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, sent := req.BasicAuth()
	index := strings.HasSuffix(req.URL.Path, "/wp-json/")
	if req.URL.Scheme != "https" || req.URL.Host != "example.com" || (index && sent) || (!index && (user != "ck_example" || password != "cs_example")) ||
		strings.Contains(req.URL.RawQuery, "consumer_") {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.calls = append(s.calls, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/shop/wp-json/wc/v3"))
	s.queries = append(s.queries, req.URL.Query())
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
		var rows list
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
			require.NoError(t, registry.Register(woocommerce.New(&http.Client{Transport: s})))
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
	require.NoError(t, err)
	return report
}

func TestOneStoreTypedTwoWaysIsOneAccount(t *testing.T) {
	for name, typed := range map[string]string{
		"no scheme":          "example.com/shop",
		"another spelling":   " HTTPS://Example.COM.:443/shop/ ",
		"a page of the site": "https://example.com/shop/wp-admin/admin.php?page=wc-settings",
		"the API":            "https://example.com//shop/wp-json/wc/v3",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: `[]`}), func(t *testing.T, executor integrations.Executor, _ *shop) {
				report := check(t, executor, credentialsOf(typed))
				assert.Equal(t, "example.com/shop", report.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			})
		})
	}
}

func TestAnAddressThatIsNoStoreIsNotCalled(t *testing.T) {
	for name, typed := range map[string]string{
		"empty":         "",
		"plain HTTP":    "http://example.com",
		"a user":        "https://user@example.com",
		"another port":  "https://example.com:8443",
		"no domain":     "https://localhost",
		"an IP literal": "https://[::1]",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: `[]`}), func(t *testing.T, executor integrations.Executor, s *shop) {
				report := check(t, executor, credentialsOf(typed))
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				assert.Empty(t, s.calls)
			})
		})
	}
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
				require.NotEmpty(t, s.calls)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				assert.Empty(t, report.GetAccountId())
				page := read(t, executor, "customers", "", nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.False(t, page.GetComplete())
				assert.Empty(t, page.GetOperations())
				assert.Equal(t, "GET /orders", s.calls[0])
				assert.Equal(t, "GET /customers", s.calls[len(s.calls)-1])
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
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		streams := report.GetImportStreams()
		require.Len(t, streams, 2)
		assert.Equal(t, "customers", streams[0].GetId())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, streams[0].GetIssue().GetKind())
		assert.Equal(t, "orders", streams[1].GetId())
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, streams[1].GetAvailability())
	})
}

func TestTheDefaultClientRefusesAPrivateAddress(t *testing.T) {
	for _, store := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		t.Run(store, func(t *testing.T) {
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(woocommerce.New(nil)))
			request := &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentialsOf(store))},
			}
			t.Run("embedded", func(t *testing.T) {
				// The issue is that of any store that does not answer, so the dial shows who refused it.
				var refused error
				report, err := registry.CheckConnection(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
					ConnectDone: func(_, _ string, err error) { refused = err },
				}), request)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
				assert.ErrorIs(t, refused, ssrf.ErrProhibitedIP)
			})
			t.Run("grpc", func(t *testing.T) {
				report := check(t, integrationstest.Remote(t, registry), credentialsOf(store))
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
			})
		})
	}
}

func importRequest(stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	mode := "backfill"
	if stream == "customers" {
		mode = "all"
	}
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, StreamId: stream, SyncMode: mode,
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, stream, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(stream, checkpoint, window))
	require.NoError(t, err)
	return page
}

// upTo are the ids from 1 to count.
func upTo(count int) []int {
	return lo.Times(count, func(i int) int { return i + 1 })
}

// customerList answers pages of the customers with these ids, as WooCommerce pages them by offset. It leaves a hidden
// one out as WooCommerce does, after it applied the limit.
func customerList(ids *[]int, hidden ...int) func(*http.Request) reply {
	return func(req *http.Request) reply {
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(req.URL.Query().Get("per_page"))
		rows := []object{}
		for i := offset; i < min(offset+limit, len(*ids)); i++ {
			id := (*ids)[i]
			if slices.Contains(hidden, id) {
				continue
			}
			rows = append(rows, object{
				"id": id, "email": fmt.Sprintf("c%d@example.com", id), "first_name": "", "last_name": "",
				"billing": object{"first_name": "John", "last_name": "Doe", "phone": "+1 (415) 555-0100"},
			})
		}
		return reply{body: jsontest.Of(rows), total: strconv.Itoa(len(*ids))}
	}
}

// customers are the ones of customerList as the import gives them.
func customers(ids []int) []*v1.Customer {
	return lo.Map(ids, func(id int, _ int) *v1.Customer {
		return &v1.Customer{
			ExternalId: strconv.Itoa(id), Email: fmt.Sprintf("c%d@example.com", id), FirstName: "John", LastName: "Doe", Phone: "+14155550100",
		}
	})
}

func imported(page *v1.ReadImportPageResponse) []*v1.Customer {
	return lo.Map(page.GetOperations(), func(operation *v1.ImportOperation, _ int) *v1.Customer { return operation.GetCustomer() })
}

// readAll reads the customers from the checkpoint to the end.
func readAll(t *testing.T, executor integrations.Executor, checkpoint string) []*v1.Customer {
	t.Helper()
	var all []*v1.Customer
	for range 20 {
		page := read(t, executor, "customers", checkpoint, nil)
		require.Nil(t, page.GetIssue())
		all = append(all, imported(page)...)
		if page.GetComplete() {
			return all
		}
		checkpoint = string(page.GetCheckpoint())
	}
	require.FailNow(t, "the read does not end")
	return nil
}

func TestNoCustomerIsSkippedWhenOthersAreDeletedDuringTheRead(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, s *shop) {
		ids := upTo(130)
		s.answer = customerList(&ids)
		first := read(t, executor, "customers", "", nil)
		require.Nil(t, first.GetIssue())
		require.False(t, first.GetComplete())
		ids = ids[10:] // Ten read customers go, and ten unread ones move onto read places.
		got := append(imported(first), readAll(t, executor, string(first.GetCheckpoint()))...)
		assert.Empty(t, cmp.Diff(customers(upTo(130)), got, protocmp.Transform()))
		assert.Equal(t, url.Values{
			"orderby": {"id"}, "order": {"asc"}, "per_page": {"50"}, "_fields": {"id,email,first_name,last_name,billing"},
		}, s.queries[0])
	})
}

func TestARowLeftOutOfAPageDoesNotEndTheRead(t *testing.T) {
	ids := upTo(130)
	// 50 is the last row of the first page.
	each(t, customerList(&ids, 20, 50), func(t *testing.T, executor integrations.Executor, _ *shop) {
		shown := slices.DeleteFunc(upTo(130), func(id int) bool { return id == 20 || id == 50 })
		assert.Empty(t, cmp.Diff(customers(shown), readAll(t, executor, ""), protocmp.Transform()))
	})
}

func TestAStoreThatIgnoresTheOffsetEndsInAnError(t *testing.T) {
	ids := upTo(80)
	each(t, func(req *http.Request) reply {
		ignored := req.Clone(req.Context())
		query := ignored.URL.Query()
		query.Del("offset")
		ignored.URL.RawQuery = query.Encode()
		return customerList(&ids)(ignored)
	}, func(t *testing.T, executor integrations.Executor, s *shop) {
		first := read(t, executor, "customers", "", nil)
		require.NotEmpty(t, first.GetCheckpoint())
		_, err := executor.ReadImportPage(t.Context(), importRequest("customers", string(first.GetCheckpoint()), nil))
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{"GET /customers", "GET /customers"}, s.calls)
	})
}

func TestTheAddressTheSiteGivesItself(t *testing.T) {
	const setup = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	for name, test := range map[string]struct {
		index reply
		want  v1.IssueKind
	}{
		"the same": {reply{body: `{"url":"https://example.com/shop","home":"https://example.com/shop"}`}, 0},
		// The other address is another site's, so only the one of the proxy can match.
		"behind a proxy":         {reply{body: `{"url":"http://Example.com/shop/","home":"https://front.example.com"}`}, 0},
		"behind a proxy's port":  {reply{body: `{"url":"http://example.com:80/shop/","home":"https://front.example.com"}`}, 0},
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
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				account := "example.com/shop"
				if test.want != 0 {
					account = ""
				}
				assert.Equal(t, account, report.GetAccountId())
			})
		})
	}
}

// order is the sample after changes.
func order(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	return jsontest.Edit(t, sampleOrder, changes...)
}

func set(name string, value any) jsontest.Change { return jsontest.Replace("/"+name, value) }

// orders is a page of these orders.
func orders(rows ...string) string {
	return jsontest.Of(lo.Map(rows, func(row string, _ int) json.RawMessage { return json.RawMessage(row) }))
}

func TestPastOrders(t *testing.T) {
	rows := orders(
		sampleOrder,
		order(t, set("id", 728), set("date_paid_gmt", nil)),
		order(t, set("id", 729), set("status", "trash")),
		order(t, set("id", 730), set("date_paid_gmt", "2026-12-02T00:00:00")),
	)
	each(t, fixed(reply{body: rows}), func(t *testing.T, executor integrations.Executor, s *shop) {
		page := read(t, executor, "orders", "", &v1.ImportReadWindow{OccurredBefore: "2026-12-01T10:00:00.5Z"})
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(sample(), page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
		require.Len(t, s.queries, 1)
		assert.Equal(t, "2026-12-01T10:00:01", s.queries[0].Get("before"))
		assert.Equal(t, "true", s.queries[0].Get("dates_are_gmt"))
		assert.Equal(t, "any", s.queries[0].Get("status"))

		read(t, executor, "orders", "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		require.Len(t, s.queries, 2)
		assert.Equal(t, "2026-12-01T09:59:59", s.queries[1].Get("modified_after"))
		assert.Equal(t, "2026-12-01T11:00:01", s.queries[1].Get("modified_before"))
		assert.Equal(t, "true", s.queries[1].Get("dates_are_gmt"))

		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, read(t, executor, "orders", "", nil).GetIssue().GetKind())
	})
}

// sample is the sample order as the contract has it. It names no SKU, which the store reads from the product of now.
func sample() *v1.Order {
	return &v1.Order{
		ExternalId: "727", OccurredAt: "2017-03-22T19:28:08Z", UpdatedAt: "2017-03-22T19:28:08Z",
		Currency: "USD", Total: "29.35", Email: "john.doe@example.com",
		Lines: []*v1.OrderLine{
			{ProductId: "93", Name: "Woo Single #1", Quantity: "2", UnitPrice: "3.00"},
			{ProductId: "22", VariantId: "23", Name: "Ship Your Idea &ndash; Color: Black, Size: M Test", Quantity: "1", UnitPrice: "12.00"},
		},
	}
}

// delivery is a callback about an order, signed with a key.
func delivery(key, topic, body string) *v1.VerifyCallbackRequest {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(body))
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"webhookSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "x-wc-webhook-signature", Values: [][]byte{[]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))}},
			{Name: "x-wc-webhook-topic", Values: [][]byte{[]byte(topic)}},
		},
	}
}

func deliver(t *testing.T, executor integrations.Executor, key, topic, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), delivery(key, topic, body))
	require.NoError(t, err)
	return response
}

// delivered is the one order of a delivery.
func delivered(t *testing.T, events *v1.BusinessEvents) *v1.Order {
	t.Helper()
	require.Len(t, events.GetOperations(), 1)
	return events.GetOperations()[0].GetOrder()
}

func TestAPaidOrderDelivery(t *testing.T) {
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		first := deliver(t, executor, secret, "order.created", sampleOrder).GetBusinessEvents()
		assert.Empty(t, cmp.Diff(sample(), delivered(t, first), protocmp.Transform()))
		assert.NotEmpty(t, first.GetDeliveryId())
		// The same snapshot is the same delivery.
		again := deliver(t, executor, secret, "order.updated", order(t, set("status", "completed"))).GetBusinessEvents()
		assert.Empty(t, cmp.Diff(sample(), delivered(t, again), protocmp.Transform()))
		assert.Equal(t, first.GetDeliveryId(), again.GetDeliveryId())
		collected := order(t, set("payment_method", "cod"), set("status", "completed"))
		cash := deliver(t, executor, secret, "order.updated", collected).GetBusinessEvents()
		assert.Empty(t, cmp.Diff(sample(), delivered(t, cash), protocmp.Transform()))
	})
}

func TestADeliveryThatReportsNoOrder(t *testing.T) {
	for name, test := range map[string]struct {
		key, topic, body string
		want             v1.CallbackOutcome
	}{
		"forged":         {"another-secret-value", "order.created", sampleOrder, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"ping":           {"another-secret-value", "", "webhook_id=12", v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"unpaid":         {secret, "order.created", order(t, set("date_paid_gmt", nil)), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"failed":         {secret, "order.updated", order(t, set("status", "failed")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"trashed":        {secret, "order.updated", order(t, set("status", "trash")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"cash to come":   {secret, "order.created", order(t, set("payment_method", "cod")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"another topic":  {secret, "product.updated", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"not JSON":       {secret, "order.created", `{`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"not an order":   {secret, "order.created", `{"id":1}`, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"negative total": {secret, "order.created", order(t, set("total", "-1.00")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
				response := deliver(t, executor, test.key, test.topic, test.body)
				assert.Equal(t, test.want, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
				// Anyone can sign with an empty key.
				req := delivery("", "order.created", sampleOrder)
				req.Settings = settings
				reply, err := executor.VerifyCallback(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

// An order reads the same through a webhook and the import, with its refunds and its cancellation.
func TestAnOrderAsItStandsNow(t *testing.T) {
	stand := func(status string, more ...jsontest.Change) string {
		return order(t, append([]jsontest.Change{set("status", status), set("date_modified_gmt", "2017-04-01T08:00:00")}, more...)...)
	}
	returned := set("refunds", list{
		object{"id": 731, "reason": "", "total": "-4.35"},
		object{"id": 730, "reason": "", "total": "-10.00"},
		object{"id": 732, "reason": "restocked", "total": "-0.00"},
	})
	cash, completed := set("payment_method", "cod"), set("date_completed_gmt", "2017-03-25T10:00:00")
	for name, test := range map[string]struct {
		body                string
		cancelled, refunded bool
	}{
		"partly refunded":        {body: stand("completed", returned), refunded: true},
		"refunded":               {body: stand("refunded", returned), refunded: true},
		"cancelled":              {body: stand("cancelled"), cancelled: true},
		"cash refunded":          {body: stand("refunded", returned, cash, completed), refunded: true},
		"cash taken then undone": {body: stand("processing", cash, completed)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if strings.HasSuffix(req.URL.Path, "/orders/727/refunds") {
					return reply{body: `[{"id":730,"date_created_gmt":"2017-03-28T09:00:00"},{"id":731,"date_created_gmt":"2017-03-29T09:00:00"}]`}
				}
				return reply{body: orders(test.body)}
			}, func(t *testing.T, executor integrations.Executor, s *shop) {
				const changed = "2017-04-01T08:00:00Z"
				want := sample()
				want.UpdatedAt = changed
				if test.cancelled {
					want.CancelledAt = changed
				}
				if test.refunded {
					want.Refunds = []*v1.OrderRefund{
						{ExternalId: "730", OccurredAt: changed, Total: "10.00"}, {ExternalId: "731", OccurredAt: changed, Total: "4.35"},
					}
				}
				events := deliver(t, executor, secret, "order.updated", test.body).GetBusinessEvents()
				assert.Empty(t, cmp.Diff(want, delivered(t, events), protocmp.Transform()))

				// Only the import reads when a refund was made.
				dated := proto.CloneOf(want)
				if test.refunded {
					dated.Refunds[0].OccurredAt = "2017-03-28T09:00:00Z"
					dated.Refunds[1].OccurredAt = "2017-03-29T09:00:00Z"
				}
				page := read(t, executor, "orders", "", pastOrders)
				require.Len(t, page.GetOperations(), 1)
				assert.Empty(t, cmp.Diff(dated, page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
				require.NotEmpty(t, s.queries)
				fields := strings.Split(s.queries[0].Get("_fields"), ",")
				assert.Contains(t, fields, "refunds")
				assert.Contains(t, fields, "date_completed_gmt")
			})
		})
	}
}

// Every change of the snapshot is a delivery of its own, so that a caller that drops repeats keeps it.
func TestEachSnapshotIsItsOwnDelivery(t *testing.T) {
	first, second := object{"id": 730, "total": "-10.00"}, object{"id": 731, "total": "-1.00"}
	snapshots := map[string]string{
		"paid":           sampleOrder,
		"a refund":       order(t, set("refunds", list{first})),
		"another refund": order(t, set("refunds", list{first, second})),
		"cancelled":      order(t, set("status", "cancelled")),
		"another total":  order(t, set("total", "30.00")),
	}
	each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		seen := map[string]string{}
		for name, body := range snapshots {
			id := deliver(t, executor, secret, "order.updated", body).GetBusinessEvents().GetDeliveryId()
			assert.NotEmpty(t, id, name)
			assert.NotContains(t, seen, id, "%s is taken for %s", name, seen[id])
			seen[id] = name
		}
	})
}

func TestAnOrderTheImportCannotReturnIsNamed(t *testing.T) {
	const (
		invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
		unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	)
	tests := []struct {
		name   string
		change jsontest.Change
		want   v1.SkippedRecordReason
	}{
		{"points for a currency", set("currency", "POINTS"), unrepresentable},
		{"no currency", set("currency", ""), invalid},
		{"a negative total", set("total", "-1.00"), unrepresentable},
		{"no total", set("total", ""), invalid},
		{"no time of a change", set("date_modified_gmt", nil), invalid},
		{"no time of the payment", set("date_paid_gmt", "yesterday"), invalid},
		{"a refund without a total", set("refunds", list{object{"id": 730}}), invalid},
	}
	var rows []string
	for i, test := range tests {
		rows = append(rows, order(t, test.change, set("id", i+1)))
	}
	// An unpaid order is not the stream's, however broken.
	rows = append(rows, order(t, set("date_paid_gmt", nil), set("currency", "POINTS")))
	each(t, fixed(reply{body: orders(rows...)}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		page := read(t, executor, "orders", "", pastOrders)
		require.Len(t, page.GetOperations(), len(tests))
		for i, test := range tests {
			skipped := page.GetOperations()[i].GetSkipped()
			assert.Equal(t, strconv.Itoa(i+1), skipped.GetExternalId(), test.name)
			assert.Equal(t, test.want, skipped.GetReason(), test.name)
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
		t.Run(name, func(t *testing.T) {
			body := order(t, set("prices_include_tax", test.taxed), set("line_items", list{
				object{"quantity": test.quantity, "subtotal": test.subtotal, "subtotal_tax": "1.00", "sku": nil},
			}))
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, _ *shop) {
				lines := delivered(t, deliver(t, executor, secret, "order.created", body).GetBusinessEvents()).GetLines()
				if test.want == "" {
					assert.Empty(t, lines)
					return
				}
				require.Len(t, lines, 1)
				assert.Equal(t, test.want, lines[0].GetUnitPrice())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) v1.IssueKind {
	t.Helper()
	response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/shop", Access: integrations.ByCredentials(credentials)}, TopicId: "orders", Url: address, Active: active,
		VerificationSettings: map[string]string{"webhookSecret": secret},
	})
	require.NoError(t, err)
	return response.GetIssue().GetKind()
}

// webhooks lists what the store has and answers every change with another reply.
func webhooks(present string, change reply) func(*http.Request) reply {
	return func(req *http.Request) reply {
		if req.Method == http.MethodGet {
			return reply{body: present}
		}
		return change
	}
}

func TestSubscription(t *testing.T) {
	present := jsontest.Of(list{
		object{"id": 1, "topic": "order.created", "delivery_url": address, "status": "disabled"},
		object{"id": 2, "topic": "order.created", "delivery_url": address},
		object{"id": 3, "topic": "order.updated", "delivery_url": "https://other.example.com/hook"},
	})
	made := func(topic string) object {
		return object{"name": "Sphericon " + topic, "secret": secret, "status": "active", "topic": topic, "delivery_url": address}
	}
	for name, test := range map[string]struct {
		present string
		active  bool
		change  reply
		calls   []string
		bodies  []object
	}{
		"first": {`[]`, true, reply{status: http.StatusCreated, body: `{"id":9}`},
			[]string{"GET /webhooks", "POST /webhooks", "POST /webhooks"}, []object{made("order.created"), made("order.updated")}},
		"again": {present, true, reply{body: `{"id":1}`},
			[]string{"GET /webhooks", "PUT /webhooks/1", "POST /webhooks", "DELETE /webhooks/2"},
			[]object{{"name": "Sphericon order.created", "secret": secret, "status": "active"}, made("order.updated")}},
		"released": {present, false, reply{body: `{"id":1}`},
			[]string{"GET /webhooks", "DELETE /webhooks/2", "DELETE /webhooks/1"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, webhooks(test.present, test.change), func(t *testing.T, executor integrations.Executor, s *shop) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, test.active))
				assert.Equal(t, test.calls, s.calls)
				require.Len(t, s.bodies, len(test.bodies))
				for i, body := range test.bodies {
					jsontest.Same(t, []byte(s.bodies[i]), jsontest.Of(body))
				}
			})
		})
	}
}

func TestAReadOnlyKeyMakesNoWebhook(t *testing.T) {
	refused := reply{status: http.StatusUnauthorized, body: `{"code":"woocommerce_rest_authentication_error"}`}
	each(t, webhooks(`[]`, refused), func(t *testing.T, executor integrations.Executor, _ *shop) {
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, subscribe(t, executor, true))
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(woocommerce.New(&http.Client{Transport: &shop{answer: fixed(reply{body: `[]`})}})))
	integrationstest.SettingsVersions(t, registry, woocommerce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, "example.com/shop", report.GetAccountId())
		})
}

// A line the contract cannot hold is left out, and its order stays.
func TestALineWithoutAPriceIsLeftOut(t *testing.T) {
	body := order(t, set("line_items", list{
		object{"name": "free of a subtotal", "quantity": 1},
		object{"name": "a credit", "quantity": 1, "subtotal": "-1.00"},
		object{"name": "kept", "quantity": 1, "subtotal": "6.00"},
	}))
	want := sample()
	want.Lines = []*v1.OrderLine{{Name: "kept", Quantity: "1", UnitPrice: "6.00"}}
	each(t, fixed(reply{body: orders(body)}), func(t *testing.T, executor integrations.Executor, _ *shop) {
		page := read(t, executor, "orders", "", pastOrders)
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(want, page.GetOperations()[0].GetEvent().GetOrder(), protocmp.Transform()))
		events := deliver(t, executor, secret, "order.updated", body).GetBusinessEvents()
		assert.Empty(t, cmp.Diff(want, delivered(t, events), protocmp.Transform()))
	})
}

func TestAPageNamesWhatItCannotReadOfARefund(t *testing.T) {
	body := orders(order(t, set("refunds", list{object{"id": 730, "total": "-1.00"}})))
	// A refund the store no longer has keeps the time of the order.
	kept := sample()
	kept.Refunds = []*v1.OrderRefund{{ExternalId: "730", OccurredAt: "2017-03-22T19:28:08Z", Total: "1.00"}}
	for name, test := range map[string]struct {
		refunds reply
		issue   v1.IssueKind
		want    []*v1.ImportOperation
	}{
		"throttled": {refunds: reply{status: http.StatusTooManyRequests, body: `{}`}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"undated": {refunds: reply{body: `[{"id":730}]`}, want: []*v1.ImportOperation{{Effect: &v1.ImportOperation_Skipped{
			Skipped: &v1.SkippedRecord{ExternalId: "727", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
		}}}},
		"deleted since": {refunds: reply{body: `[]`}, want: []*v1.ImportOperation{{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: kept}},
		}}}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(req *http.Request) reply {
				if strings.HasSuffix(req.URL.Path, "/refunds") {
					return test.refunds
				}
				return reply{body: body}
			}, func(t *testing.T, executor integrations.Executor, _ *shop) {
				page := read(t, executor, "orders", "", pastOrders)
				assert.Equal(t, test.issue, page.GetIssue().GetKind())
				assert.Empty(t, cmp.Diff(test.want, page.GetOperations(), protocmp.Transform()))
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
				assert.Equal(t, test.want, check(t, executor, credentials).GetIssue().GetKind())
				page := read(t, executor, "customers", "", nil)
				assert.Equal(t, test.want, page.GetIssue().GetKind())
				assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
			})
		})
	}
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: woocommerce.ID, SettingsVersion: 1, Id: "example.com/other", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "customers", SyncMode: "all"})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "orders", Url: "https://example.com/hook", Active: true, VerificationSettings: map[string]string{"webhookSecret": "example-secret"}})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{}), func(t *testing.T, executor integrations.Executor, s *shop) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.calls)
			})
		})
	}
}
