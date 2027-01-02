package stripe_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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
	"github.com/getsphericon/integrations/providers/stripe"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	liveKey = "rk_live_example"
	testKey = "rk_test_example"
	secret  = "whsec_example_signing_secret"

	customerID     = "cus_Na6dX7aXxi11N4"
	eventID        = "evt_1NG8Du2eZvKYlo2CUI79vXWy"
	invoiceID      = "in_1MtHbELkdIwHu7ixl4OzzPMv"
	productID      = "prod_NWjs8kKbJWmuuc"
	subscriptionID = "sub_1MowQVLkdIwHu7ixeRlqHVzs"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// account answers GET requests by path and keeps those it was sent.
type account struct {
	answers map[string]string
	status  map[string]int
	// refused is a status for one request with its query.
	refused map[string]int
	sent    []string
}

func (a *account) RoundTrip(req *http.Request) (*http.Response, error) {
	auth := req.Header.Get("Authorization")
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "api.stripe.com" || req.Header.Get("Stripe-Version") == "" ||
		(auth != "Bearer "+liveKey && auth != "Bearer "+testKey) {
		a.sent = append(a.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.URL.RequestURI()
	a.sent = append(a.sent, call)
	status, answer := http.StatusNotFound, `{"error":{"type":"invalid_request_error"}}`
	if known, ok := a.answers[req.URL.Path]; ok {
		status, answer = http.StatusOK, known
	}
	header := http.Header{}
	if set := a.status[req.URL.Path]; set != 0 {
		status, answer = set, `{"error":{}}`
		header.Set("Location", "https://example.com/elsewhere")
	}
	if set := a.refused[call]; set != 0 {
		status, answer = set, `{"error":{"code":"resource_missing"}}`
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, open func() *account, run func(t *testing.T, executor integrations.Executor, a *account)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := open()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(stripe.New(&http.Client{Transport: a})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, a)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, key string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Access: integrations.ByCredentials(map[string]string{"apiKey": key})},
	})
	require.NoError(t, err)
	return reply
}

func working() *account {
	return &account{answers: map[string]string{
		"/v1/account": `{"id":"acct_1Nv0FGQ9RKHgCVdK","object":"account"}`, "/v1/customers": `{"data":[]}`, "/v1/products": `{"data":[]}`,
	}}
}

// The requests of a check, in their order.
const (
	accountCall   = "/v1/account"
	customersCall = "/v1/customers?limit=1"
	productsCall  = "/v1/products?limit=1"
)

func TestTheAccountIsNamedApartInTestMode(t *testing.T) {
	for name, test := range map[string]struct{ key, want string }{
		"live": {liveKey, "acct_1Nv0FGQ9RKHgCVdK"},
		"test": {testKey, "acct_1Nv0FGQ9RKHgCVdK:test"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := check(t, executor, test.key)
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, reply.GetAccess())
				assert.Equal(t, test.want, reply.GetAccountId())
				assert.Nil(t, reply.GetIssue())
				assert.Equal(t, []string{accountCall, customersCall, productsCall}, a.sent)
			})
		})
	}
}

func TestARefusedConnection(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		key, path string
		status    int
		access    v1.CheckState
		issue     v1.IssueKind
		sent      []string
	}{
		"a secret key":    {"sk_live_example", "", 0, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"no key":          {"", "", 0, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"an expired key":  {liveKey, "/v1/account", 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{accountCall}},
		"no account read": {liveKey, "/v1/account", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{accountCall}},
		"no customers read": {liveKey, "/v1/customers", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
			[]string{accountCall, customersCall}},
		"no products read": {liveKey, "/v1/products", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
			[]string{accountCall, customersCall, productsCall}},
		"throttled": {liveKey, "/v1/account", 429, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{accountCall}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.status = map[string]int{test.path: test.status}
				return a
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := check(t, executor, test.key)
				assert.Equal(t, test.access, reply.GetAccess())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Empty(t, reply.GetAccountId())
				assert.Equal(t, test.sent, a.sent)
			})
		})
	}
}

func importRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Id: "acct_1", Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})}, StreamId: "customers", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

// imported are the operations of a page that holds these customers.
func imported(customers ...*v1.Customer) []*v1.ImportOperation {
	return lo.Map(customers, func(customer *v1.Customer, _ int) *v1.ImportOperation {
		return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
	})
}

func TestCustomersAreImportedByPages(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"/v1/customers": `{"object":"list","has_more":true,"data":[
			{"id":"cus_NffrFeUfNV2Hib","object":"customer","email":"ada@example.com","name":"Ada Lovelace","phone":"+44 20 7946 0958","preferred_locales":["en-GB","fr"]},
			{"id":"cus_2","object":"customer","email":null,"name":null,"phone":null,"preferred_locales":[]}]}`}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		page := read(t, executor, "cus_1", nil)
		assert.Nil(t, page.GetIssue())
		assert.False(t, page.GetComplete())
		assert.Equal(t, "cus_2", string(page.GetCheckpoint()))
		assert.Equal(t, []string{"/v1/customers?limit=100&starting_after=cus_1"}, a.sent)
		// Neither has an email subscription: Stripe records no consent.
		assert.Empty(t, cmp.Diff(imported(
			&v1.Customer{
				ExternalId: "cus_NffrFeUfNV2Hib", Email: "ada@example.com", Phone: "+442079460958", Locale: "en-GB",
				Properties: map[string]*structpb.Value{"custom.name": structpb.NewStringValue("Ada Lovelace")},
			},
			&v1.Customer{ExternalId: "cus_2"},
		), page.GetOperations(), protocmp.Transform()))
	})
}

func TestTheLastPageAndRefusedReads(t *testing.T) {
	first := []string{"/v1/customers?limit=100"}
	for name, test := range map[string]struct {
		status   int
		window   *v1.ImportReadWindow
		issue    v1.IssueKind
		complete bool
		sent     []string
	}{
		"last page": {0, nil, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true, first},
		"changes":   {0, &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z"}, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, false, nil},
		"refused":   {401, nil, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, false, first},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				return &account{answers: map[string]string{"/v1/customers": `{"has_more":false,"data":[]}`}, status: map[string]int{"/v1/customers": test.status}}
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				page := read(t, executor, "", test.window)
				assert.Equal(t, test.issue, page.GetIssue().GetKind())
				assert.Equal(t, test.complete, page.GetComplete())
				assert.Empty(t, page.GetOperations())
				assert.Equal(t, test.sent, a.sent)
			})
		})
	}
}

func sign(key string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func header(at time.Time, body string) string {
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), sign(secret, at, body))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return deliverTo(t, executor, map[string]string{"signingSecret": secret}, signature, body)
}

// deliverTo delivers to a source with these settings.
func deliverTo(t *testing.T, executor integrations.Executor, settings map[string]string, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook", Body: []byte(body),
		Settings: settings,
		Headers:  []*v1.CallbackHeader{{Name: "Stripe-Signature", Values: [][]byte{[]byte(signature)}}},
	})
	require.NoError(t, err)
	return reply
}

// reference is the one that a genuine delivery of the body names.
func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	reply := deliver(t, executor, header(time.Now(), body), body)
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	references := reply.GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

// created is the time of the events: 2026-12-01T10:00:00Z.
const created = 1796119200

// event is a delivery about content, whose changed attributes had the values of previous, nil when it is no update.
func event(eventType string, content, previous any) string {
	data := object{"object": content}
	if previous != nil {
		data["previous_attributes"] = previous
	}
	return jsontest.Of(object{
		"id": eventID, "object": "event", "api_version": "2026-12-16.endive", "created": created, "livemode": true, "type": eventType, "data": data,
	})
}

func items(price string, quantity int, periodEnd int) object {
	return object{"object": "list", "data": list{object{
		"id": "si_1", "quantity": quantity, "current_period_end": periodEnd,
		"price": object{"id": price, "product": productID, "unit_amount": 2900, "currency": "eur", "recurring": object{"interval": "month"}},
	}}}
}

// subscription is a subscription object with the attributes of more over the usual ones.
func subscription(status string, more object) object {
	usual := object{
		"id": subscriptionID, "object": "subscription", "customer": customerID, "currency": "eur", "status": status,
		"description": "for secret@example.com", "cancel_at": nil, "cancel_at_period_end": false, "trial_end": nil,
		"items": items("price_basic", 1, created+86400),
	}
	maps.Copy(usual, more)
	return usual
}

func invoice(total, paid, due int, currency string) object {
	return object{
		"id": invoiceID, "object": "invoice", "customer": customerID, "currency": currency, "number": "A1B2C3D4-0001",
		"total": total, "amount_paid": paid, "amount_due": due, "billing_reason": "subscription_cycle", "attempt_count": 2, "next_payment_attempt": created + 3600,
		"customer_email": "secret@example.com",
		"parent":         object{"type": "subscription_details", "subscription_details": object{"subscription": subscriptionID}},
	}
}

func TestWhichEventsAreReported(t *testing.T) {
	const (
		createdType = "customer.subscription.created"
		updatedType = "customer.subscription.updated"
		deletedType = "customer.subscription.deleted"
		trialType   = "customer.subscription.trial_will_end"
		leavesAt    = 1798000000
	)
	paid := event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil)
	for name, test := range map[string]struct {
		body, kind string
	}{
		"started":                    {event(createdType, subscription("active", nil), nil), "started"},
		"started on trial":           {event(createdType, subscription("trialing", nil), nil), "started"},
		"awaiting its first payment": {event(createdType, subscription("incomplete", nil), nil), ""},
		"first payment made":         {event(updatedType, subscription("active", nil), object{"status": "incomplete"}), "started"},
		"first payment never made":   {event(updatedType, subscription("incomplete_expired", nil), object{"status": "incomplete"}), ""},
		"expired unpaid":             {event(deletedType, subscription("incomplete_expired", nil), nil), ""},
		"canceled":                   {event(deletedType, subscription("canceled", nil), nil), "canceled"},
		"a renewal": {
			event(updatedType, subscription("active", nil), object{"latest_invoice": "in_0", "items": items("price_basic", 1, created)}), "",
		},
		"a trial over":      {event(updatedType, subscription("active", nil), object{"status": "trialing"}), ""},
		"a payment overdue": {event(updatedType, subscription("past_due", nil), object{"status": "active"}), ""},
		"another plan":      {event(updatedType, subscription("active", nil), object{"items": items("price_pro", 1, created)}), "changed"},
		"another quantity":  {event(updatedType, subscription("active", nil), object{"items": items("price_basic", 5, created)}), "changed"},
		"to be canceled": {
			event(updatedType, subscription("active", object{"cancel_at_period_end": true, "cancel_at": leavesAt}), object{"cancel_at_period_end": false, "cancel_at": nil}),
			"cancellation",
		},
		"to be canceled on a date":  {event(updatedType, subscription("active", object{"cancel_at": leavesAt}), object{"cancel_at": nil}), "cancellation"},
		"another cancellation date": {event(updatedType, subscription("active", object{"cancel_at": leavesAt}), object{"cancel_at": 1797000000}), ""},
		"the cancellation withdrawn": {
			event(updatedType, subscription("active", nil), object{"cancel_at_period_end": true, "cancel_at": leavesAt}), "changed",
		},
		"ended by the update": {event(updatedType, subscription("canceled", nil), object{"status": "active"}), ""},
		// Of a subscription that goes on, the same change is a cancellation withdrawn.
		"ended by the update as scheduled": {
			event(updatedType, subscription("canceled", nil), object{"status": "active", "cancel_at_period_end": true, "cancel_at": leavesAt}), "",
		},
		"trial about to end":          {event(trialType, subscription("trialing", object{"trial_end": created + 259200}), nil), "trial_ending"},
		"trial ended at once":         {event(trialType, subscription("trialing", object{"trial_end": created}), nil), ""},
		"paid":                        {paid, "paid"},
		"an invoice of nothing":       {event("invoice.paid", invoice(0, 0, 0, "eur"), nil), ""},
		"a failed payment":            {event("invoice.payment_failed", invoice(2900, 0, 2900, "eur"), nil), "failed"},
		"an invoice without a person": {jsontest.Edit(t, paid, jsontest.Replace("/data/object/customer", nil)), ""},
		"another type":                {event("customer.created", object{"id": "cus_1"}, nil), ""},
		"a connected account": {
			jsontest.Edit(t, event(createdType, subscription("active", nil), nil), jsontest.Add("/account", "acct_other")), "",
		},
		"a thin event":                 {`{"id":"evt_1","object":"v2.core.event","type":"v1.billing.meter.error_report_triggered"}`, ""},
		"a thin event of a known type": {jsontest.Edit(t, paid, jsontest.Replace("/object", "v2.core.event")), ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, a *account) {
				if test.kind == "" {
					reply := deliver(t, executor, header(time.Now(), test.body), test.body)
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, reply.GetOutcome())
					assert.Nil(t, reply.GetBusinessEvents())
					return
				}
				named := reference(t, executor, test.body)
				assert.Equal(t, test.kind, named.GetKind())
				assert.Nil(t, named.GetPerson())
				var facts object
				require.NoError(t, json.Unmarshal(named.GetFacts(), &facts))
				assert.NotEmpty(t, facts)
				for name, value := range facts {
					assert.NotContains(t, fmt.Sprint(value), "@", name)
				}
				assert.Empty(t, a.sent)
			})
		})
	}
}

// Stripe can make two events of one occurrence, which only the object and the type tell apart.
func TestAFactIsNamedByWhatHappensOnce(t *testing.T) {
	const second = "evt_second"
	for name, test := range map[string]struct {
		body, id string
	}{
		"paid":               {event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil), "paid:" + invoiceID},
		"started":            {event("customer.subscription.created", subscription("active", nil), nil), "started:" + subscriptionID},
		"first payment made": {event("customer.subscription.updated", subscription("active", nil), object{"status": "incomplete"}), "started:" + subscriptionID},
		"canceled":           {event("customer.subscription.deleted", subscription("canceled", nil), nil), "canceled:" + subscriptionID},
		"trial about to end": {
			event("customer.subscription.trial_will_end", subscription("trialing", object{"trial_end": created + 259200}), nil),
			fmt.Sprintf("trial_ending:%s:%d", subscriptionID, created+259200),
		},
		"changed":          {event("customer.subscription.updated", subscription("active", nil), object{"items": items("price_pro", 1, created)}), eventID},
		"to be canceled":   {event("customer.subscription.updated", subscription("active", object{"cancel_at": 1798000000}), object{"cancel_at": nil}), eventID},
		"a failed payment": {event("invoice.payment_failed", invoice(2900, 0, 2900, "eur"), nil), eventID},
	} {
		t.Run(name, func(t *testing.T) {
			again := test.id
			if test.id == eventID {
				again = second
			}
			each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
				for _, delivery := range []struct{ body, want string }{
					{test.body, test.id},
					{jsontest.Edit(t, test.body, jsontest.Replace("/id", second)), again},
				} {
					assert.Equal(t, delivery.want, reference(t, executor, delivery.body).GetDeliveryId())
					operations := resolve(t, executor, liveKey, delivery.body).GetOperations().GetItems()
					require.Len(t, operations, 2)
					assert.Equal(t, delivery.want, operations[1].GetMessageId())
				}
			})
		})
	}
}

// The body is hashed once however many signatures the header lists, or anyone could keep the
// receiver busy with one request.
func TestManySignaturesCostOneDigest(t *testing.T) {
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
		now := time.Now()
		signatures := fmt.Sprintf("t=%d", now.Unix()) + strings.Repeat(",v1="+strings.Repeat("0", 64), 800)
		body := strings.Repeat(" ", 1<<20)
		started := time.Now()
		for range 10 {
			require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, deliver(t, executor, signatures, body).GetOutcome())
		}
		// 800 digests of a megabyte, ten times over, take seconds. One each takes milliseconds.
		assert.LessOrEqual(t, time.Since(started), time.Second)
		// Every signature was read: a right one after the forged ones lets the body through, which is no event.
		signed := deliver(t, executor, signatures+",v1="+sign(secret, now, body), body)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, signed.GetOutcome())
	})
}

// Stripe gives every customer an id, so an answer without one is broken.
func TestACustomerWithoutAnIdFailsThePage(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"/v1/customers": `{"has_more":false,"data":[{"email":"ada@example.com"}]}`}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		_, err := executor.ReadImportPage(t.Context(), importRequest("", nil))
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{"/v1/customers?limit=100"}, a.sent)
	})
}

func TestARefusedCursorStartsTheListingOver(t *testing.T) {
	for name, status := range map[string]int{"bad request": http.StatusBadRequest, "not found": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				return &account{
					answers: map[string]string{"/v1/customers": `{"has_more":true,"data":[{"id":"cus_first"}]}`},
					refused: map[string]int{"/v1/customers?limit=100&starting_after=cus_gone": status},
				}
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				page := read(t, executor, "cus_gone", nil)
				assert.Nil(t, page.GetIssue())
				assert.False(t, page.GetComplete())
				assert.Equal(t, "cus_first", string(page.GetCheckpoint()))
				assert.Empty(t, cmp.Diff(imported(&v1.Customer{ExternalId: "cus_first"}), page.GetOperations(), protocmp.Transform()))
				assert.Equal(t, []string{"/v1/customers?limit=100&starting_after=cus_gone", "/v1/customers?limit=100"}, a.sent)
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	body := event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil)
	now := time.Now()
	verified, forged := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signature string
		want      v1.CallbackOutcome
	}{
		"signed":            {header(now, body), verified},
		"while rolled":      {fmt.Sprintf("t=%d,v1=%s,v1=%s,v0=00,extra=1", now.Unix(), sign("whsec_old", now, body), sign(secret, now, body)), verified},
		"another secret":    {fmt.Sprintf("t=%d,v1=%s", now.Unix(), sign("whsec_other", now, body)), forged},
		"only scheme v0":    {fmt.Sprintf("t=%d,v0=%s", now.Unix(), sign(secret, now, body)), forged},
		"another body":      {header(now, body+" "), forged},
		"replayed later":    {header(now.Add(-6*time.Minute), body), forged},
		"from the future":   {header(now.Add(6*time.Minute), body), forged},
		"another timestamp": {fmt.Sprintf("t=%d,v1=%s", now.Unix()+1, sign(secret, now, body)), forged},
		"no timestamp":      {"v1=" + sign(secret, now, body), forged},
		"unsigned":          {"", forged},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := deliver(t, executor, test.signature, body)
				assert.Equal(t, test.want, reply.GetOutcome())
				assert.Equal(t, test.want == verified, reply.GetBusinessEvents() != nil)
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body := event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil)
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"signingSecret": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				now := time.Now()
				// Anyone can sign with an empty key.
				reply := deliverTo(t, executor, settings, fmt.Sprintf("t=%d,v1=%s", now.Unix(), sign("", now, body)), body)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	paid := event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil)
	for name, body := range map[string]string{
		"not JSON":             `event`,
		"no id":                jsontest.Edit(t, paid, jsontest.Remove("/id")),
		"no time":              jsontest.Edit(t, paid, jsontest.Remove("/created")),
		"an empty object":      event("invoice.paid", object{}, nil),
		"an object unreadable": event("invoice.paid", "in_1", nil),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := deliver(t, executor, header(time.Now(), body), body)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestAReferenceIsNamedByTheObjectAndKeepsTheFacts(t *testing.T) {
	// A business chooses some ids itself, and they can be long.
	long := strings.Repeat("p", 500)
	for name, test := range map[string]struct{ body, id, price string }{
		"a subscription": {
			event("customer.subscription.created", subscription("active", object{"items": items(long, 1, created+86400)}), nil), subscriptionID, long,
		},
		"an invoice": {event("invoice.paid", invoice(2900, 2900, 2900, "eur"), nil), invoiceID, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
				named := reference(t, executor, test.body)
				assert.Equal(t, test.id, named.GetId())
				assert.True(t, integrations.ValidNotificationReference(named))
				operations := resolve(t, executor, liveKey, test.body).GetOperations().GetItems()
				require.Len(t, operations, 2)
				var properties struct{ PriceID string }
				require.NoError(t, json.Unmarshal(operations[1].GetTrack().GetPropertiesJson(), &properties))
				assert.Equal(t, test.price, properties.PriceID)
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, key, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Id: "acct_1", Access: integrations.ByCredentials(map[string]string{"apiKey": key})},
		Reference: reference(t, executor, body),
	})
	require.NoError(t, err)
	return reply
}

const (
	customerPath = "/v1/customers/" + customerID
	productPath  = "/v1/products/" + productID
)

func known() *account {
	return &account{answers: map[string]string{
		customerPath: jsontest.Of(object{"id": customerID, "object": "customer", "email": "ada@example.com", "name": "Ada Lovelace"}),
		productPath:  jsontest.Of(object{"id": productID, "object": "product", "name": "Pro"}),
	}}
}

// subscribed are the recorded properties of a subscription: the usual ones and those of more.
func subscribed(status string, more object) object {
	usual := object{
		"currentPeriodEndsAt": "2026-12-02T10:00:00Z", "interval": "month", "priceId": "price_basic", "productId": productID,
		"quantity": 1, "status": status, "subscriptionId": subscriptionID,
	}
	maps.Copy(usual, more)
	return usual
}

// invoiced are the recorded properties of an invoice: the usual ones and those of more.
func invoiced(currency string, more object) object {
	usual := object{
		"billingReason": "subscription_cycle", "currency": currency, "invoiceId": invoiceID, "invoiceNumber": "A1B2C3D4-0001", "subscriptionId": subscriptionID,
	}
	maps.Copy(usual, more)
	return usual
}

func TestAnEventIsAboutItsCustomer(t *testing.T) {
	// paid is an invoice of a sum in minor units that was paid in full, and recorded is the sum as the event has it.
	paid := func(sum int, currency string) string {
		return event("invoice.paid", invoice(sum, sum, sum, currency), nil)
	}
	recorded := func(amount json.Number) object { return object{"amountPaid": amount, "total": amount} }
	for name, test := range map[string]struct {
		body, action string
		properties   object
	}{
		"a price in another currency than the subscription": {
			event("customer.subscription.created", subscription("active", object{"currency": "jpy"}), nil), "Subscription Started",
			subscribed("active", object{"currency": "JPY", "plan": "Pro"}),
		},
		"a subscription": {
			event("customer.subscription.created", subscription("trialing", object{"trial_end": created + 86400}), nil), "Subscription Started",
			subscribed("trialing", object{"currency": "EUR", "plan": "Pro", "trialEndsAt": "2026-12-02T10:00:00Z", "unitAmount": json.Number("29.00")}),
		},
		// The balance of the customer covered a part, and the payment was more than the rest.
		"a payment": {
			event("invoice.paid", invoice(2905, 2505, 2405, "eur"), nil), "Invoice Paid",
			invoiced("EUR", object{"amountPaid": json.Number("25.05"), "total": json.Number("29.05")}),
		},
		"a failure in a currency without cents": {
			event("invoice.payment_failed", invoice(500, 0, 400, "jpy"), nil), "Payment Failed",
			invoiced("JPY", object{"amountDue": 400, "attemptCount": 2, "nextPaymentAttemptAt": "2026-12-01T11:00:00Z", "total": 500}),
		},
		"a currency without cents in hundredths": {paid(500, "isk"), "Invoice Paid", invoiced("ISK", recorded("5.00"))},
		"another in hundredths":                  {paid(500, "ugx"), "Invoice Paid", invoiced("UGX", recorded("5.00"))},
		"a currency in whole units":              {paid(500, "mga"), "Invoice Paid", invoiced("MGA", recorded("500"))},
		"a code that ISO 4217 has no more":       {paid(500, "std"), "Invoice Paid", invoiced("STD", recorded("5.00"))},
		"an unknown currency":                    {paid(500, "zzz"), "Invoice Paid", invoiced("ZZZ", nil)},
		"a currency of three decimals":           {paid(5, "kwd"), "Invoice Paid", invoiced("KWD", recorded("0.005"))},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
				operations := resolve(t, executor, liveKey, test.body).GetOperations().GetItems()
				require.Len(t, operations, 2)
				person, track := operations[0], operations[1]
				jsontest.Same(t, person.GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","name":"Ada Lovelace"}`)
				assert.Empty(t, person.GetUserId())
				assert.Equal(t, test.action, track.GetTrack().GetAction())
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(test.properties))
				assert.NotEmpty(t, track.GetMessageId())
				assert.Equal(t, track.GetMessageId(), person.GetMessageId())
				assert.EqualValues(t, created, track.GetOccurredAt().GetSeconds())
			})
		})
	}
}

func TestAnEventThatCannotBeResolved(t *testing.T) {
	const notFound = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
	body := event("customer.subscription.created", subscription("active", nil), nil)
	person := []string{customerPath}
	for name, test := range map[string]struct {
		key, path, answer string
		status            int
		ignored           v1.NotificationIgnoreReason
		issue             v1.IssueKind
		reason            string
		sent              []string
	}{
		"no email":            {key: liveKey, path: customerPath, answer: `{"id":"cus_1","email":null}`, reason: "no email address", sent: person},
		"a test key":          {key: testKey, reason: "different modes"},
		"a deleted customer":  {key: liveKey, path: customerPath, answer: `{"id":"cus_1","deleted":true}`, ignored: notFound, sent: person},
		"no customer":         {key: liveKey, path: customerPath, status: 404, ignored: notFound, sent: person},
		"a lost permission":   {key: liveKey, path: customerPath, status: 403, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, sent: person},
		"a refused key":       {key: liveKey, path: customerPath, status: 401, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, sent: person},
		"a throttled product": {key: liveKey, path: productPath, status: 429, issue: v1.IssueKind_ISSUE_KIND_THROTTLED, sent: []string{customerPath, productPath}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := known()
				a.status = map[string]int{test.path: test.status}
				if test.answer != "" {
					a.answers[test.path] = test.answer
				}
				return a
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := resolve(t, executor, test.key, body)
				assert.Equal(t, test.ignored, reply.GetIgnored())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Equal(t, test.sent, a.sent)
				operations := reply.GetOperations().GetItems()
				if test.reason == "" {
					assert.Empty(t, operations)
					return
				}
				require.Len(t, operations, 1)
				assert.Contains(t, operations[0].GetIgnore().GetReason(), test.reason)
			})
		})
	}
}

func TestAPlanThatIsGoneIsLeftOut(t *testing.T) {
	body := event("customer.subscription.deleted", subscription("canceled", object{
		"cancellation_details": object{"reason": "cancellation_requested", "feedback": "too_expensive", "comment": "private words"},
	}), nil)
	each(t, func() *account {
		a := known()
		delete(a.answers, productPath)
		return a
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		operations := resolve(t, executor, liveKey, body).GetOperations().GetItems()
		require.Len(t, operations, 2)
		// The comment is the customer's own words, so it is left out too.
		jsontest.Same(t, operations[1].GetTrack().GetPropertiesJson(), jsontest.Of(subscribed("canceled", object{
			"currency": "EUR", "unitAmount": json.Number("29.00"), "cancellationFeedback": "too_expensive", "cancellationReason": "cancellation_requested",
		})))
		assert.Equal(t, []string{customerPath, productPath}, a.sent)
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(stripe.New(&http.Client{Transport: working()})))
	integrationstest.SettingsVersions(t, registry, stripe.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body     string
		want     v1.IssueKind
		complete bool
	}{
		"missing": {`{"has_more":false}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, false},
		"empty":   {`{"has_more":false,"data":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, true},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account { return &account{answers: map[string]string{"/v1/customers": test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *account) {
					page := read(t, executor, "", nil)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.Equal(t, test.complete, page.GetComplete())
				})
		})
	}
}
