package chargebee_test

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/chargebee"
)

const (
	key      = "test_example_key"
	username = "webhooks"
	password = "example-webhook-password"
)

var credentials = map[string]string{"site": "example-test", "apiKey": key}

// site answers GET requests by path and keeps those it was sent.
type site struct {
	answers map[string]string
	status  map[string]int
	refused map[string]int
	sent    []string
}

func (s *site) RoundTrip(req *http.Request) (*http.Response, error) {
	user, secret, sent := req.BasicAuth()
	if req.Method != http.MethodGet || req.URL.Host != "example-test.chargebee.com" || !sent || user != key || secret != "" {
		return nil, fmt.Errorf("unexpected request")
	}
	call := req.URL.RequestURI()
	s.sent = append(s.sent, call)
	path := strings.TrimPrefix(req.URL.Path, "/api/v2")
	status, answer := http.StatusNotFound, `{"api_error_code":"resource_not_found"}`
	if known, ok := s.answers[path]; ok {
		status, answer = http.StatusOK, known
	}
	header := http.Header{}
	if set := s.status[path]; set != 0 {
		status, answer = set, `{}`
		header.Set("Location", "https://example.com/elsewhere")
	}
	if set := s.refused[req.URL.Query().Get("offset")]; set != 0 {
		status, answer = set, `{}`
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func each(t *testing.T, open func() *site, run func(t *testing.T, executor integrations.Executor, s *site)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := open()
			registry := executor.NewRegistry()
			if err := registry.Register(chargebee.New(&http.Client{Transport: s})); err != nil {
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

func working() *site {
	return &site{answers: map[string]string{
		"/customers":                     `{"list":[]}`,
		"/items":                         `{"list":[]}`,
		"/item_prices/basic-EUR-monthly": `{"item_price":{"id":"basic-EUR-monthly","item_id":"basic"}}`,
		"/items/basic":                   `{"item":{"id":"basic","name":"basic-plan","external_name":"Basic"}}`,
	}}
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestConnections(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	invalid := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	for name, test := range map[string]struct {
		account map[string]string
		path    string
		status  int
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"connected":           {account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE},
		"a site elsewhere":    {account: map[string]string{"site": "evil.example.com/x", "apiKey": key}, access: unavailable, issue: invalid},
		"no key":              {account: map[string]string{"site": "example-test"}, access: unavailable, issue: invalid},
		"a refused key":       {account: credentials, path: "/customers", status: 401, access: unavailable, issue: invalid},
		"no such site":        {account: credentials, path: "/customers", status: 404, access: unavailable, issue: invalid},
		"no catalog read":     {account: credentials, path: "/items", status: 403, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"Product Catalog 1.0": {account: credentials, path: "/items", status: 400, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"throttled":           {account: credentials, path: "/customers", status: 429, access: unknown, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.status = map[string]int{test.path: test.status}
				return s
			}, func(t *testing.T, executor integrations.Executor, s *site) {
				reply := check(t, executor, test.account)
				wantID := ""
				if test.issue == v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					wantID = "example-test"
				}
				if reply.GetAccess() != test.access || reply.GetIssue().GetKind() != test.issue || reply.GetAccountId() != wantID {
					t.Errorf("check = %v", reply)
				}
			})
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Id: "example-test", Access: integrations.ByCredentials(credentials)}, StreamId: "customers",
		SyncMode: "all", Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCustomersArePagedWithinAPeriod(t *testing.T) {
	each(t, func() *site {
		return &site{answers: map[string]string{"/customers": `{"list":[{"customer":{"id":"cus_1","first_name":"Ada","last_name":"Lovelace",
			"email":"ada@example.com","phone":"+44 20 7946 0958","company":"Engines","locale":"en-GB"}},{"customer":{"id":"cus_2"}}],
			"next_offset":"[\"1612890918000\",\"230000000081\"]"}`}}
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"})
		if page.GetComplete() || string(page.GetCheckpoint()) != `["1612890918000","230000000081"]` || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		want := "/api/v2/customers?limit=100&sort_by%5Basc%5D=created_at&updated_at%5Bafter%5D=1796083199&updated_at%5Bbefore%5D=1796169601"
		if !slices.Equal(s.sent, []string{want}) {
			t.Errorf("sent %v", s.sent)
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetExternalId() != "cus_1" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
			person.GetFirstName() != "Ada" || person.GetLocale() != "en-GB" || person.GetEmailSubscription() != nil ||
			person.GetProperties()["custom.company"].GetStringValue() != "Engines" {
			t.Errorf("customer = %v", person)
		}
	})
}

func TestTheLastPageAndRefusedReads(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		200: v1.IssueKind_ISSUE_KIND_UNSPECIFIED, 403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
	} {
		each(t, func() *site {
			s := working()
			if status != 200 {
				s.status = map[string]int{"/customers": status}
			}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			if page.GetIssue().GetKind() != issue || page.GetComplete() != (status == 200) {
				t.Errorf("page = %v", page)
			}
		})
	}
}

func TestARefusedOffsetStartsTheListingOver(t *testing.T) {
	each(t, func() *site {
		s := working()
		s.refused = map[string]int{"gone": 400}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		if page := read(t, executor, "gone", nil); !page.GetComplete() || len(s.sent) != 2 {
			t.Errorf("page = %v after %v", page, s.sent)
		}
	})
}

func basic(user, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret))
}

func deliver(t *testing.T, executor integrations.Executor, authorization, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"username": username, "password": password},
		Headers: []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(authorization)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// occurred is the time of the events: 2026-12-01T10:00:00Z.
const occurred = 1796119200

func event(eventType, content string) string {
	return fmt.Sprintf(`{"id":"ev_1","object":"event","api_version":"v2","occurred_at":%d,"event_type":%q,"content":{
		"customer":{"id":"cus_1","first_name":"Ada","last_name":"Lovelace","email":"ada@example.com"},%s}}`, occurred, eventType, content)
}

func subscription(status, more string) string {
	return fmt.Sprintf(`"subscription":{"id":"sub_1","currency_code":"EUR","status":%q,"billing_period_unit":"month",
		"current_term_end":%d,"subscription_items":[{"item_price_id":"basic-EUR-monthly","item_type":"plan","quantity":1,"unit_price":2900}]%s}`,
		status, occurred+86400, more)
}

func invoice(status, currency string, total, paid, due int) string {
	return fmt.Sprintf(`"invoice":{"id":"INV-1","subscription_id":"sub_1","status":%q,"currency_code":%q,"total":%d,"amount_paid":%d,
		"amount_due":%d,"next_retry_at":%d,"dunning_attempts":[{"attempt":1},{"attempt":2}],"billing_address":{"email":"other@example.com"}},
		"transaction":{"error_text":"private words"}`, status, currency, total, paid, due, occurred+3600)
}

func TestWhichEventsAreReported(t *testing.T) {
	trial := fmt.Sprintf(`,"trial_end":%d`, occurred+259200)
	for name, test := range map[string]struct {
		body, kind, id string
	}{
		"started":                   {event("subscription_created", subscription("active", "")), "started", "started:sub_1"},
		"started on trial":          {event("subscription_created", subscription("in_trial", trial)), "started", "started:sub_1"},
		"to start later":            {event("subscription_created", subscription("future", "")), "", ""},
		"a future one starts":       {event("subscription_started", subscription("active", "")), "started", "started:sub_1"},
		"reactivated":               {event("subscription_reactivated", subscription("active", "")), "started", "ev_1"},
		"a renewal":                 {event("subscription_renewed", subscription("active", "")), "", ""},
		"a trial over":              {event("subscription_activated", subscription("active", "")), "", ""},
		"changed":                   {event("subscription_changed", subscription("active", "")), "changed", "ev_1"},
		"cancellation withdrawn":    {event("subscription_scheduled_cancellation_removed", subscription("active", "")), "changed", "ev_1"},
		"to be canceled":            {event("subscription_cancellation_scheduled", subscription("non_renewing", "")), "cancellation", "ev_1"},
		"canceled":                  {event("subscription_cancelled", subscription("cancelled", `,"cancelled_at":1796119000`)), "canceled", "canceled:sub_1:1796119000"},
		"trial about to end":        {event("subscription_trial_end_reminder", subscription("in_trial", trial)), "trial_ending", fmt.Sprintf("trial_ending:sub_1:%d", occurred+259200)},
		"a trial reminder too late": {event("subscription_trial_end_reminder", subscription("active", trial)), "", ""},
		"paid":                      {event("payment_succeeded", invoice("paid", "EUR", 2900, 2900, 0)), "paid", "paid:INV-1"},
		"paid in part":              {event("payment_succeeded", invoice("payment_due", "EUR", 2900, 100, 2800)), "", ""},
		"a failed payment":          {event("payment_failed", invoice("payment_due", "EUR", 2900, 0, 2900)), "failed", "ev_1"},
		"a failure of no invoice":   {event("payment_failed", `"transaction":{"id":"txn_1"}`), "", ""},
		"another type":              {event("customer_created", `"x":1`), "", ""},
		"API version 1":             {strings.Replace(event("subscription_changed", subscription("active", "")), `"v2"`, `"v1"`, 1), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := deliver(t, executor, basic(username, password), test.body)
				if test.kind == "" {
					if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
						t.Errorf("reply = %v", reply)
					}
					return
				}
				references := reply.GetBusinessEvents().GetNotificationReferences()
				if len(references) != 1 || references[0].GetKind() != test.kind || references[0].GetDeliveryId() != test.id ||
					references[0].GetPerson().GetEmail() != "ada@example.com" || !integrations.ValidNotificationReference(references[0]) ||
					strings.Contains(string(references[0].GetFacts()), "private words") {
					t.Errorf("reply = %v", reply)
				}
				// A retry is the same occurrence.
				again := deliver(t, executor, basic(username, password), test.body).GetBusinessEvents().GetNotificationReferences()
				if again[0].GetDeliveryId() != test.id {
					t.Errorf("retry = %v", again)
				}
			})
		})
	}
}

func TestAuthentication(t *testing.T) {
	body := event("subscription_changed", subscription("active", ""))
	for name, test := range map[string]struct {
		authorization string
		want          v1.CallbackOutcome
	}{
		"the member's":     {basic(username, password), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
		"another password": {basic(username, "guess"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"another user":     {basic("guess", password), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"a bearer token":   {"Bearer " + password, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"none":             {"", v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				if reply := deliver(t, executor, test.authorization, body); reply.GetOutcome() != test.want {
					t.Errorf("outcome = %v", reply.GetOutcome())
				}
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	for _, body := range []string{`event`, `{"event_type":"subscription_changed"}`} {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
			if reply := deliver(t, executor, basic(username, password), body); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
				t.Errorf("outcome = %v", reply.GetOutcome())
			}
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, basic(username, password), body).GetBusinessEvents().GetNotificationReferences()[0]
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Id: "example-test", Access: integrations.ByCredentials(credentials)},
		Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestAnEventIsAboutItsCustomer(t *testing.T) {
	for name, test := range map[string]struct {
		body, action, properties string
	}{
		"a subscription": {
			event("subscription_created", subscription("active", "")), "Subscription Started",
			`{"currency":"EUR","currentPeriodEndsAt":"2026-12-02T10:00:00Z","interval":"month","plan":"Basic","priceId":"basic-EUR-monthly",` +
				`"productId":"basic","quantity":1,"status":"active","subscriptionId":"sub_1","unitAmount":29.00}`,
		},
		"a payment": {
			event("payment_succeeded", invoice("paid", "EUR", 2905, 2905, 0)), "Invoice Paid",
			`{"amountPaid":29.05,"currency":"EUR","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1","total":29.05}`,
		},
		"a failure without decimals": {
			event("payment_failed", invoice("payment_due", "JPY", 500, 0, 500)), "Payment Failed",
			`{"amountDue":500,"attemptCount":2,"currency":"JPY","invoiceId":"INV-1","invoiceNumber":"INV-1",` +
				`"nextPaymentAttemptAt":"2026-12-01T11:00:00Z","subscriptionId":"sub_1","total":500}`,
		},
		"a payment in hundredths of a currency without cents": {
			event("payment_succeeded", invoice("paid", "UGX", 2900, 2900, 0)), "Invoice Paid",
			`{"amountPaid":29.00,"currency":"UGX","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1","total":29.00}`,
		},
		"a payment in hundredths of a unit with four decimals": {
			event("payment_succeeded", invoice("paid", "CLF", 2900, 2900, 0)), "Invoice Paid",
			`{"amountPaid":29.00,"currency":"CLF","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1","total":29.00}`,
		},
		"a payment in a code that ISO 4217 has no more": {
			event("payment_succeeded", invoice("paid", "ANG", 2900, 2900, 0)), "Invoice Paid",
			`{"amountPaid":29.00,"currency":"ANG","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1","total":29.00}`,
		},
		"a payment in whole units": {
			event("payment_succeeded", invoice("paid", "MGA", 2900, 2900, 0)), "Invoice Paid",
			`{"amountPaid":2900,"currency":"MGA","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1","total":2900}`,
		},
		"a payment in an unknown currency": {
			event("payment_succeeded", invoice("paid", "ZZZ", 2900, 2900, 0)), "Invoice Paid",
			`{"currency":"ZZZ","invoiceId":"INV-1","invoiceNumber":"INV-1","subscriptionId":"sub_1"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				track := items[1]
				if string(items[0].GetIdentify().GetTraitsJson()) != `{"email":"ada@example.com","name":"Ada Lovelace"}` ||
					items[0].GetUserId() != "" || track.GetTrack().GetAction() != test.action ||
					string(track.GetTrack().GetPropertiesJson()) != test.properties || track.GetOccurredAt().GetSeconds() != occurred {
					t.Errorf("items = %v\n%s", items, track.GetTrack().GetPropertiesJson())
				}
			})
		})
	}
}

func TestResolvingThePlan(t *testing.T) {
	body := event("subscription_changed", subscription("active", ""))
	for name, test := range map[string]struct {
		status int
		issue  v1.IssueKind
	}{
		"gone":                {404, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"Product Catalog 1.0": {400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"forbidden":           {403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.status = map[string]int{"/item_prices/basic-EUR-monthly": test.status}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := resolve(t, executor, body)
				if reply.GetIssue().GetKind() != test.issue || (test.status == 404) != (len(reply.GetOperations().GetItems()) == 2) {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func TestACustomerWithoutAnEmailIsIgnored(t *testing.T) {
	body := strings.Replace(event("subscription_changed", subscription("active", "")), `"email":"ada@example.com"`, `"email":""`, 1)
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		items := resolve(t, executor, body).GetOperations().GetItems()
		if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
			t.Errorf("items = %v", items)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(chargebee.New(&http.Client{Transport: working()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, chargebee.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{
					ProviderId: chargebee.ID, SettingsVersion: version,
					Access: integrations.ByCredentials(map[string]string{"site": example.Account["site"], "apiKey": key}),
				},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsList(t *testing.T) {
	each(t, func() *site { return &site{answers: map[string]string{"/customers": `{}`}} },
		func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
				t.Errorf("page = %v", page)
			}
		})
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		if page := read(t, executor, "", nil); page.GetIssue() != nil || !page.GetComplete() {
			t.Errorf("an empty list: %v", page)
		}
	})
}
