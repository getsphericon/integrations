package stripe_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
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
	"github.com/getsphericon/integrations/providers/stripe"
)

const (
	liveKey = "rk_live_example"
	testKey = "rk_test_example"
	secret  = "whsec_example_signing_secret"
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
	if req.Method != http.MethodGet || req.URL.Host != "api.stripe.com" || req.Header.Get("Stripe-Version") == "" ||
		(auth != "Bearer "+liveKey && auth != "Bearer "+testKey) {
		return nil, fmt.Errorf("unexpected request")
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
			if err := registry.Register(stripe.New(&http.Client{Transport: a})); err != nil {
				t.Fatal(err)
			}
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
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func working() *account {
	return &account{answers: map[string]string{
		"/v1/account": `{"id":"acct_1Nv0FGQ9RKHgCVdK","object":"account"}`, "/v1/customers": `{"data":[]}`, "/v1/products": `{"data":[]}`,
	}}
}

func TestTheAccountIsNamedApartInTestMode(t *testing.T) {
	for key, want := range map[string]string{liveKey: "acct_1Nv0FGQ9RKHgCVdK", testKey: "acct_1Nv0FGQ9RKHgCVdK:test"} {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
			if reply := check(t, executor, key); reply.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || reply.GetAccountId() != want {
				t.Errorf("check = %v, want account %s", reply, want)
			}
		})
	}
}

func TestARefusedConnection(t *testing.T) {
	available, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		key, path string
		status    int
		access    v1.CheckState
		issue     v1.IssueKind
	}{
		"a secret key":      {"sk_live_example", "", 0, available, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no key":            {"", "", 0, available, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"an expired key":    {liveKey, "/v1/account", 401, available, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no account read":   {liveKey, "/v1/account", 403, available, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no customers read": {liveKey, "/v1/customers", 403, available, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no products read":  {liveKey, "/v1/products", 403, available, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":         {liveKey, "/v1/account", 429, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.status = map[string]int{test.path: test.status}
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				if reply := check(t, executor, test.key); reply.GetAccess() != test.access || reply.GetIssue().GetKind() != test.issue || reply.GetAccountId() != "" {
					t.Errorf("check = %v", reply)
				}
			})
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Id: "acct_1", Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})}, StreamId: "customers", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCustomersAreImportedByPages(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"/v1/customers": `{"object":"list","has_more":true,"data":[
			{"id":"cus_NffrFeUfNV2Hib","object":"customer","email":"ada@example.com","name":"Ada Lovelace","phone":"+44 20 7946 0958","preferred_locales":["en-GB","fr"]},
			{"id":"cus_2","object":"customer","email":null,"name":null,"phone":null,"preferred_locales":[]}]}`}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		page := read(t, executor, "cus_1", nil)
		if page.GetComplete() || string(page.GetCheckpoint()) != "cus_2" || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		if !slices.Equal(a.sent, []string{"/v1/customers?limit=100&starting_after=cus_1"}) {
			t.Errorf("sent %v", a.sent)
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetExternalId() != "cus_NffrFeUfNV2Hib" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
			person.GetLocale() != "en-GB" || person.GetProperties()["custom.name"].GetStringValue() != "Ada Lovelace" || person.GetEmailSubscription() != nil {
			t.Errorf("customer = %v", person)
		}
	})
}

func TestTheLastPageAndRefusedReads(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		window *v1.ImportReadWindow
		issue  v1.IssueKind
	}{
		"last page": {0, nil, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"changes":   {0, &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z"}, v1.IssueKind_ISSUE_KIND_UNSUPPORTED},
		"refused":   {401, nil, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				return &account{answers: map[string]string{"/v1/customers": `{"has_more":false,"data":[]}`}, status: map[string]int{"/v1/customers": test.status}}
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				page := read(t, executor, "", test.window)
				if page.GetIssue().GetKind() != test.issue || page.GetComplete() != (test.issue == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
					t.Errorf("page = %v", page)
				}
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
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook", Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Stripe-Signature", Values: [][]byte{[]byte(signature)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// created is the time of the events: 2026-12-01T10:00:00Z.
const created = 1796119200

func event(eventType, object, previous string) string {
	if previous != "" {
		previous = `,"previous_attributes":` + previous
	}
	return fmt.Sprintf(`{"id":"evt_1NG8Du2eZvKYlo2CUI79vXWy","object":"event","api_version":"2026-12-16.endive","created":%d,"livemode":true,
		"type":%q,"data":{"object":%s%s}}`, created, eventType, object, previous)
}

func items(price string, quantity int, periodEnd int) string {
	return fmt.Sprintf(`{"object":"list","data":[{"id":"si_1","quantity":%d,"current_period_end":%d,
		"price":{"id":%q,"product":"prod_NWjs8kKbJWmuuc","unit_amount":2900,"currency":"eur","recurring":{"interval":"month"}}}]}`, quantity, periodEnd, price)
}

// subscription is a subscription object with the attributes of more over the usual ones.
func subscription(status, more string) string {
	object := map[string]any{}
	_ = json.Unmarshal([]byte(`{"id":"sub_1MowQVLkdIwHu7ixeRlqHVzs","object":"subscription","customer":"cus_Na6dX7aXxi11N4","currency":"eur",
		"status":"`+status+`","cancel_at":null,"cancel_at_period_end":false,"trial_end":null,"items":`+items("price_basic", 1, created+86400)+`}`), &object)
	_ = json.Unmarshal([]byte("{"+more+"}"), &object)
	raw, _ := json.Marshal(object)
	return string(raw)
}

func invoice(total, paid, due int, currency string) string {
	return fmt.Sprintf(`{"id":"in_1MtHbELkdIwHu7ixl4OzzPMv","object":"invoice","customer":"cus_Na6dX7aXxi11N4","currency":%q,"number":"A1B2C3D4-0001",
		"total":%d,"amount_paid":%d,"amount_due":%d,"billing_reason":"subscription_cycle","attempt_count":2,"next_payment_attempt":%d,
		"customer_email":"secret@example.com",
		"parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_1MowQVLkdIwHu7ixeRlqHVzs"}}}`,
		currency, total, paid, due, created+3600)
}

func TestWhichEventsAreReported(t *testing.T) {
	const (
		createdType = "customer.subscription.created"
		updatedType = "customer.subscription.updated"
		deletedType = "customer.subscription.deleted"
		trialType   = "customer.subscription.trial_will_end"
	)
	renewal := `{"latest_invoice":"in_0","items":` + items("price_basic", 1, created) + `}`
	for name, test := range map[string]struct {
		body, kind string
	}{
		"started":                     {event(createdType, subscription("active", ""), ""), "started"},
		"started on trial":            {event(createdType, subscription("trialing", ""), ""), "started"},
		"awaiting its first payment":  {event(createdType, subscription("incomplete", ""), ""), ""},
		"first payment made":          {event(updatedType, subscription("active", ""), `{"status":"incomplete"}`), "started"},
		"first payment never made":    {event(updatedType, subscription("incomplete_expired", ""), `{"status":"incomplete"}`), ""},
		"expired unpaid":              {event(deletedType, subscription("incomplete_expired", ""), ""), ""},
		"canceled":                    {event(deletedType, subscription("canceled", ""), ""), "canceled"},
		"a renewal":                   {event(updatedType, subscription("active", ""), renewal), ""},
		"a trial over":                {event(updatedType, subscription("active", ""), `{"status":"trialing"}`), ""},
		"a payment overdue":           {event(updatedType, subscription("past_due", ""), `{"status":"active"}`), ""},
		"another plan":                {event(updatedType, subscription("active", ""), `{"items":`+items("price_pro", 1, created)+`}`), "changed"},
		"another quantity":            {event(updatedType, subscription("active", ""), `{"items":`+items("price_basic", 5, created)+`}`), "changed"},
		"to be canceled":              {event(updatedType, subscription("active", `"cancel_at_period_end":true,"cancel_at":1798000000`), `{"cancel_at_period_end":false,"cancel_at":null}`), "cancellation"},
		"to be canceled on a date":    {event(updatedType, subscription("active", `"cancel_at":1798000000`), `{"cancel_at":null}`), "cancellation"},
		"another cancellation date":   {event(updatedType, subscription("active", `"cancel_at":1798000000`), `{"cancel_at":1797000000}`), ""},
		"the cancellation withdrawn":  {event(updatedType, subscription("active", ""), `{"cancel_at_period_end":true,"cancel_at":1798000000}`), "changed"},
		"ended by the update":         {event(updatedType, subscription("canceled", ""), `{"status":"active"}`), ""},
		"trial about to end":          {event(trialType, subscription("trialing", fmt.Sprintf(`"trial_end":%d`, created+259200)), ""), "trial_ending"},
		"trial ended at once":         {event(trialType, subscription("trialing", fmt.Sprintf(`"trial_end":%d`, created)), ""), ""},
		"paid":                        {event("invoice.paid", invoice(2900, 2900, 2900, "eur"), ""), "paid"},
		"an invoice of nothing":       {event("invoice.paid", invoice(0, 0, 0, "eur"), ""), ""},
		"a failed payment":            {event("invoice.payment_failed", invoice(2900, 0, 2900, "eur"), ""), "failed"},
		"an invoice without a person": {event("invoice.paid", strings.Replace(invoice(2900, 2900, 2900, "eur"), `"cus_Na6dX7aXxi11N4"`, "null", 1), ""), ""},
		"another type":                {event("customer.created", `{"id":"cus_1"}`, ""), ""},
		"a connected account":         {strings.Replace(event(createdType, subscription("active", ""), ""), `"livemode"`, `"account":"acct_other","livemode"`, 1), ""},
		"a thin event":                {`{"id":"evt_1","object":"v2.core.event","type":"v1.billing.meter.error_report_triggered"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := deliver(t, executor, header(time.Now(), test.body), test.body)
				want := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
				if test.kind == "" {
					want = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
				}
				references := reply.GetBusinessEvents().GetNotificationReferences()
				if reply.GetOutcome() != want || (test.kind != "" && (len(references) != 1 || references[0].GetKind() != test.kind ||
					strings.Contains(string(references[0].GetFacts()), "@") || references[0].GetPerson() != nil)) {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

// Stripe can make two events of one occurrence, which only the object and the type tell apart.
func TestAFactIsNamedByWhatHappensOnce(t *testing.T) {
	const subscriptionID, eventID = "sub_1MowQVLkdIwHu7ixeRlqHVzs", "evt_1NG8Du2eZvKYlo2CUI79vXWy"
	trial := fmt.Sprintf(`"trial_end":%d`, created+259200)
	for name, test := range map[string]struct {
		body, id string
	}{
		"paid":               {event("invoice.paid", invoice(2900, 2900, 2900, "eur"), ""), "paid:in_1MtHbELkdIwHu7ixl4OzzPMv"},
		"started":            {event("customer.subscription.created", subscription("active", ""), ""), "started:" + subscriptionID},
		"first payment made": {event("customer.subscription.updated", subscription("active", ""), `{"status":"incomplete"}`), "started:" + subscriptionID},
		"canceled":           {event("customer.subscription.deleted", subscription("canceled", ""), ""), "canceled:" + subscriptionID},
		"trial about to end": {
			event("customer.subscription.trial_will_end", subscription("trialing", trial), ""),
			fmt.Sprintf("trial_ending:%s:%d", subscriptionID, created+259200),
		},
		"changed":          {event("customer.subscription.updated", subscription("active", ""), `{"items":`+items("price_pro", 1, created)+`}`), eventID},
		"to be canceled":   {event("customer.subscription.updated", subscription("active", `"cancel_at":1798000000`), `{"cancel_at":null}`), eventID},
		"a failed payment": {event("invoice.payment_failed", invoice(2900, 0, 2900, "eur"), ""), eventID},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
				second := strings.Replace(test.body, eventID, "evt_second", 1)
				want := []string{test.id, test.id}
				if test.id == eventID {
					want[1] = "evt_second"
				}
				for i, body := range []string{test.body, second} {
					reference := deliver(t, executor, header(time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()[0]
					operations := resolve(t, executor, liveKey, body).GetOperations().GetItems()
					if reference.GetDeliveryId() != want[i] || len(operations) != 2 || operations[1].GetMessageId() != want[i] {
						t.Errorf("delivery %q, operations %v, want %q", reference.GetDeliveryId(), operations, want[i])
					}
				}
			})
		})
	}
}

// The body is hashed once however many signatures the header lists, or anyone could keep the
// receiver busy with one request.
func TestManySignaturesCostOneDigest(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(stripe.New(nil)); err != nil {
		t.Fatal(err)
	}
	signatures := fmt.Sprintf("t=%d", time.Now().Unix()) + strings.Repeat(",v1="+strings.Repeat("0", 64), 800)
	body := strings.Repeat(" ", 1<<20)
	started := time.Now()
	for range 10 {
		if reply := deliver(t, registry, signatures, body); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
			t.Fatalf("outcome = %v", reply.GetOutcome())
		}
	}
	// 800 digests of a megabyte, ten times over, take seconds. One each takes milliseconds.
	if spent := time.Since(started); spent > time.Second {
		t.Errorf("ten forged callbacks took %v", spent)
	}
}

// Stripe gives every customer an id, so an answer without one is broken.
func TestACustomerWithoutAnIdFailsThePage(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"/v1/customers": `{"has_more":false,"data":[{"email":"ada@example.com"}]}`}}
	}, func(t *testing.T, executor integrations.Executor, _ *account) {
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Id: "acct_1", Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})}, StreamId: "customers", SyncMode: "all",
		})
		if err == nil {
			t.Fatalf("page = %v", page)
		}
	})
}

func TestARefusedCursorStartsTheListingOver(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		each(t, func() *account {
			return &account{
				answers: map[string]string{"/v1/customers": `{"has_more":true,"data":[{"id":"cus_first"}]}`},
				refused: map[string]int{"/v1/customers?limit=100&starting_after=cus_gone": status},
			}
		}, func(t *testing.T, executor integrations.Executor, a *account) {
			page := read(t, executor, "cus_gone", nil)
			if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || string(page.GetCheckpoint()) != "cus_first" || len(page.GetOperations()) != 1 ||
				!slices.Equal(a.sent, []string{"/v1/customers?limit=100&starting_after=cus_gone", "/v1/customers?limit=100"}) {
				t.Errorf("page = %v after %v", page, a.sent)
			}
		})
	}
}

func TestSignatures(t *testing.T) {
	body := event("invoice.paid", invoice(2900, 2900, 2900, "eur"), "")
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
				if reply := deliver(t, executor, test.signature, body); reply.GetOutcome() != test.want {
					t.Errorf("outcome = %v", reply.GetOutcome())
				}
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":             `event`,
		"no id":                `{"object":"event","type":"invoice.paid","created":1,"data":{"object":{}}}`,
		"an object unreadable": event("invoice.paid", `"in_1"`, ""),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				if reply := deliver(t, executor, header(time.Now(), body), body); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
					t.Errorf("outcome = %v", reply.GetOutcome())
				}
			})
		})
	}
}

func TestAReferenceIsNamedByTheObjectAndKeepsTheFacts(t *testing.T) {
	// A business chooses some ids itself, and they can be long.
	long := strings.Repeat("p", 500)
	for body, id := range map[string]string{
		event("customer.subscription.created", strings.ReplaceAll(subscription("active", ""), "price_basic", long), ""): "sub_1MowQVLkdIwHu7ixeRlqHVzs",
		event("invoice.paid", invoice(2900, 2900, 2900, "eur"), ""):                                                     "in_1MtHbELkdIwHu7ixl4OzzPMv",
	} {
		each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
			references := deliver(t, executor, header(time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()
			if len(references) != 1 || references[0].GetId() != id || !integrations.ValidNotificationReference(references[0]) {
				t.Fatalf("references = %v", references)
			}
			items := resolve(t, executor, liveKey, body).GetOperations().GetItems()
			if strings.Contains(body, long) && !strings.Contains(string(items[1].GetTrack().GetPropertiesJson()), long) {
				t.Errorf("properties = %s", items[1].GetTrack().GetPropertiesJson())
			}
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, key, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, header(time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()[0]
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: stripe.SettingsVersion, Id: "acct_1", Access: integrations.ByCredentials(map[string]string{"apiKey": key})}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

const (
	customerPath = "/v1/customers/cus_Na6dX7aXxi11N4"
	productPath  = "/v1/products/prod_NWjs8kKbJWmuuc"
)

func known() *account {
	return &account{answers: map[string]string{
		customerPath: `{"id":"cus_Na6dX7aXxi11N4","object":"customer","email":"ada@example.com","name":"Ada Lovelace"}`,
		productPath:  `{"id":"prod_NWjs8kKbJWmuuc","object":"product","name":"Pro"}`,
	}}
}

func TestAnEventIsAboutItsCustomer(t *testing.T) {
	for name, test := range map[string]struct {
		body, action, properties string
	}{
		"a price in another currency than the subscription": {
			event("customer.subscription.created", subscription("active", `"currency":"jpy"`), ""), "Subscription Started",
			`{"currency":"JPY","currentPeriodEndsAt":"2026-12-02T10:00:00Z","interval":"month","plan":"Pro","priceId":"price_basic",` +
				`"productId":"prod_NWjs8kKbJWmuuc","quantity":1,"status":"active","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs"}`,
		},
		"a subscription": {
			event("customer.subscription.created", subscription("trialing", fmt.Sprintf(`"trial_end":%d`, created+86400)), ""), "Subscription Started",
			`{"currency":"EUR","currentPeriodEndsAt":"2026-12-02T10:00:00Z","interval":"month","plan":"Pro","priceId":"price_basic",` +
				`"productId":"prod_NWjs8kKbJWmuuc","quantity":1,"status":"trialing","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs",` +
				`"trialEndsAt":"2026-12-02T10:00:00Z","unitAmount":29.00}`,
		},
		"a payment": {
			event("invoice.paid", invoice(2905, 2905, 2905, "eur"), ""), "Invoice Paid",
			`{"amountPaid":29.05,"billingReason":"subscription_cycle","currency":"EUR","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":29.05}`,
		},
		"a failure in a currency without cents": {
			event("invoice.payment_failed", invoice(500, 0, 500, "jpy"), ""), "Payment Failed",
			`{"amountDue":500,"attemptCount":2,"billingReason":"subscription_cycle","currency":"JPY","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","nextPaymentAttemptAt":"2026-12-01T11:00:00Z","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":500}`,
		},
		"a currency without cents in hundredths": {
			event("invoice.paid", invoice(500, 500, 500, "isk"), ""), "Invoice Paid",
			`{"amountPaid":5.00,"billingReason":"subscription_cycle","currency":"ISK","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":5.00}`,
		},
		"another in hundredths": {
			event("invoice.paid", invoice(500, 500, 500, "ugx"), ""), "Invoice Paid",
			`{"amountPaid":5.00,"billingReason":"subscription_cycle","currency":"UGX","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":5.00}`,
		},
		"a currency in whole units": {
			event("invoice.paid", invoice(500, 500, 500, "mga"), ""), "Invoice Paid",
			`{"amountPaid":500,"billingReason":"subscription_cycle","currency":"MGA","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":500}`,
		},
		"a code that ISO 4217 has no more": {
			event("invoice.paid", invoice(500, 500, 500, "std"), ""), "Invoice Paid",
			`{"amountPaid":5.00,"billingReason":"subscription_cycle","currency":"STD","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":5.00}`,
		},
		"an unknown currency": {
			event("invoice.paid", invoice(500, 500, 500, "zzz"), ""), "Invoice Paid",
			`{"billingReason":"subscription_cycle","currency":"ZZZ","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs"}`,
		},
		"a currency of three decimals": {
			event("invoice.paid", invoice(5, 5, 5, "kwd"), ""), "Invoice Paid",
			`{"amountPaid":0.005,"billingReason":"subscription_cycle","currency":"KWD","invoiceId":"in_1MtHbELkdIwHu7ixl4OzzPMv",` +
				`"invoiceNumber":"A1B2C3D4-0001","subscriptionId":"sub_1MowQVLkdIwHu7ixeRlqHVzs","total":0.005}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, known, func(t *testing.T, executor integrations.Executor, _ *account) {
				items := resolve(t, executor, liveKey, test.body).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				track := items[1]
				if string(items[0].GetIdentify().GetTraitsJson()) != `{"email":"ada@example.com","name":"Ada Lovelace"}` || items[0].GetUserId() != "" ||
					track.GetTrack().GetAction() != test.action || string(track.GetTrack().GetPropertiesJson()) != test.properties ||
					track.GetMessageId() == "" || items[0].GetMessageId() != track.GetMessageId() || track.GetOccurredAt().GetSeconds() != created {
					t.Errorf("items = %v\n%s", items, track.GetTrack().GetPropertiesJson())
				}
			})
		})
	}
}

func TestAnEventThatCannotBeResolved(t *testing.T) {
	body := event("customer.subscription.created", subscription("active", ""), "")
	for name, test := range map[string]struct {
		key, path, answer string
		status            int
		ignored           v1.NotificationIgnoreReason
		issue             v1.IssueKind
		reason            bool
	}{
		"no email":            {key: liveKey, path: customerPath, answer: `{"id":"cus_1","email":null}`, reason: true},
		"a test key":          {key: testKey, reason: true},
		"a deleted customer":  {key: liveKey, path: customerPath, answer: `{"id":"cus_1","deleted":true}`, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"no customer":         {key: liveKey, path: customerPath, status: 404, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"a lost permission":   {key: liveKey, path: customerPath, status: 403, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"a refused key":       {key: liveKey, path: customerPath, status: 401, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a throttled product": {key: liveKey, path: productPath, status: 429, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := known()
				a.status = map[string]int{test.path: test.status}
				if test.answer != "" {
					a.answers[test.path] = test.answer
				}
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := resolve(t, executor, test.key, body)
				items := reply.GetOperations().GetItems()
				if reply.GetIgnored() != test.ignored || reply.GetIssue().GetKind() != test.issue ||
					test.reason != (len(items) == 1 && items[0].GetIgnore().GetReason() != "") {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func TestAPlanThatIsGoneIsLeftOut(t *testing.T) {
	each(t, func() *account {
		a := known()
		delete(a.answers, productPath)
		return a
	}, func(t *testing.T, executor integrations.Executor, _ *account) {
		items := resolve(t, executor, liveKey, event("customer.subscription.deleted", subscription("canceled",
			`"cancellation_details":{"reason":"cancellation_requested","feedback":"too_expensive","comment":"private words"}`), "")).GetOperations().GetItems()
		if len(items) != 2 {
			t.Fatalf("items = %v", items)
		}
		properties := string(items[1].GetTrack().GetPropertiesJson())
		if strings.Contains(properties, "plan") || strings.Contains(properties, "private words") ||
			!strings.Contains(properties, `"cancellationFeedback":"too_expensive","cancellationReason":"cancellation_requested"`) {
			t.Errorf("properties = %s", properties)
		}
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(stripe.New(&http.Client{Transport: working()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, stripe.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: stripe.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"missing": {`{"has_more":false}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"empty":   {`{"has_more":false,"data":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account { return &account{answers: map[string]string{"/v1/customers": test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *account) {
					page := read(t, executor, "", nil)
					if page.GetIssue().GetKind() != test.want || page.GetComplete() != (test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) {
						t.Errorf("page = %v", page)
					}
				})
		})
	}
}
