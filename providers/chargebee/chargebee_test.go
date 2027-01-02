package chargebee_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/chargebee"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// key is the one of the saved settings too.
	key      = "test_example"
	username = "webhooks"
	password = "example-webhook-password"
)

var credentials = map[string]string{"site": "example-test", "apiKey": key}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// site answers GET requests by path and keeps those it was sent.
type site struct {
	answers map[string]string
	status  map[string]int
	refused map[string]int
	sent    []string
}

func (s *site) RoundTrip(req *http.Request) (*http.Response, error) {
	user, secret, sent := req.BasicAuth()
	path, api := strings.CutPrefix(req.URL.Path, "/api/v2")
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "example-test.chargebee.com" || !api ||
		!sent || user != key || secret != "" {
		s.sent = append(s.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.sent = append(s.sent, req.URL.RequestURI())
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
			require.NoError(t, registry.Register(chargebee.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

const (
	pricePath = "/item_prices/basic-EUR-monthly"
	itemPath  = "/items/basic"
)

func working() *site {
	return &site{answers: map[string]string{
		"/customers": `{"list":[]}`,
		"/items":     `{"list":[]}`,
		pricePath:    `{"item_price":{"id":"basic-EUR-monthly","item_id":"basic"}}`,
		itemPath:     `{"item":{"id":"basic","name":"basic-plan","external_name":"Basic"}}`,
	}}
}

// refusing is working with a status for one path.
func refusing(path string, status int) func() *site {
	return func() *site {
		s := working()
		s.status = map[string]int{path: status}
		return s
	}
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return reply
}

func TestConnections(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	invalid := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	customers, both := []string{"/api/v2/customers?limit=1"}, []string{"/api/v2/customers?limit=1", "/api/v2/items?limit=1"}
	for name, test := range map[string]struct {
		account map[string]string
		path    string
		status  int
		access  v1.CheckState
		issue   v1.IssueKind
		id      string
		sent    []string
	}{
		"connected":        {account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE, id: "example-test", sent: both},
		"a site elsewhere": {account: map[string]string{"site": "evil.example.com/x", "apiKey": key}, access: unavailable, issue: invalid},
		"no key":           {account: map[string]string{"site": "example-test"}, access: unavailable, issue: invalid},
		"a refused key":    {account: credentials, path: "/customers", status: 401, access: unavailable, issue: invalid, sent: customers},
		"no such site":     {account: credentials, path: "/customers", status: 404, access: unavailable, issue: invalid, sent: customers},
		"no catalog read": {
			account: credentials, path: "/items", status: 403, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, sent: both,
		},
		"Product Catalog 1.0": {
			account: credentials, path: "/items", status: 400, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, sent: both,
		},
		"throttled": {account: credentials, path: "/customers", status: 429, access: unknown, issue: v1.IssueKind_ISSUE_KIND_THROTTLED, sent: customers},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing(test.path, test.status), func(t *testing.T, executor integrations.Executor, s *site) {
				reply := check(t, executor, test.account)
				assert.Equal(t, test.access, reply.GetAccess())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Equal(t, test.id, reply.GetAccountId())
				assert.Equal(t, test.sent, s.sent)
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
	require.NoError(t, err)
	return page
}

func TestCustomersArePagedWithinAPeriod(t *testing.T) {
	const next = `["1612890918000","230000000081"]`
	each(t, func() *site {
		return &site{answers: map[string]string{"/customers": jsontest.Of(object{"next_offset": next, "list": list{
			object{"customer": object{
				"id": "cus_1", "first_name": "Ada", "last_name": "Lovelace", "email": "ada@example.com", "phone": "+44 20 7946 0958",
				"company": "Engines", "locale": "en-GB",
			}},
			object{"customer": object{"id": "cus_2"}},
		}})}}
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		page := read(t, executor, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"})
		assert.False(t, page.GetComplete())
		assert.Equal(t, next, string(page.GetCheckpoint()))
		assert.Equal(t, []string{
			"/api/v2/customers?limit=100&sort_by%5Basc%5D=created_at&updated_at%5Bafter%5D=1796083199&updated_at%5Bbefore%5D=1796169601",
		}, s.sent)
		got := lo.Map(page.GetOperations(), func(operation *v1.ImportOperation, _ int) *v1.Customer { return operation.GetCustomer() })
		assert.Empty(t, cmp.Diff([]*v1.Customer{
			{
				ExternalId: "cus_1", Email: "ada@example.com", Phone: "+442079460958", Locale: "en-GB", FirstName: "Ada", LastName: "Lovelace",
				Properties: map[string]*structpb.Value{"custom.company": structpb.NewStringValue("Engines")},
			},
			{ExternalId: "cus_2"},
		}, got, protocmp.Transform()))
	})
}

func TestTheLastPageAndRefusedReads(t *testing.T) {
	t.Run("the last page", func(t *testing.T) {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
		})
	})
	t.Run("refused", func(t *testing.T) {
		each(t, refusing("/customers", 403), func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, page.GetIssue().GetKind())
			assert.False(t, page.GetComplete())
		})
	})
}

func TestARefusedOffsetStartsTheListingOver(t *testing.T) {
	each(t, func() *site {
		s := working()
		s.refused = map[string]int{"gone": 400}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		assert.True(t, read(t, executor, "gone", nil).GetComplete())
		assert.Equal(t, []string{
			"/api/v2/customers?limit=100&offset=gone&sort_by%5Basc%5D=created_at", "/api/v2/customers?limit=100&sort_by%5Basc%5D=created_at",
		}, s.sent)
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
	require.NoError(t, err)
	return reply
}

// occurred is the time of the events: 2026-12-01T10:00:00Z.
const occurred = 1796119200

// event holds the content beside its customer.
func event(eventType string, content object) string {
	whole := object{"customer": object{"id": "cus_1", "first_name": "Ada", "last_name": "Lovelace", "email": "ada@example.com"}}
	maps.Copy(whole, content)
	return jsontest.Of(object{
		"id": "ev_1", "object": "event", "api_version": "v2", "occurred_at": occurred, "event_type": eventType, "content": whole,
	})
}

func subscription(status string, more object) object {
	whole := object{
		"id": "sub_1", "currency_code": "EUR", "status": status, "billing_period_unit": "month", "current_term_end": occurred + 86400,
		"subscription_items": list{object{"item_price_id": "basic-EUR-monthly", "item_type": "plan", "quantity": 1, "unit_price": 2900}},
	}
	maps.Copy(whole, more)
	return object{"subscription": whole}
}

func invoice(status, currency string, total, paid, due int) object {
	return object{
		"invoice": object{
			"id": "INV-1", "subscription_id": "sub_1", "status": status, "currency_code": currency, "total": total, "amount_paid": paid,
			"amount_due": due, "next_retry_at": occurred + 3600, "dunning_attempts": list{object{"attempt": 1}, object{"attempt": 2}},
			"billing_address": object{"email": "other@example.com"},
		},
		"transaction": object{"error_text": "private words"},
	}
}

func TestWhichEventsAreReported(t *testing.T) {
	const trialEnd = occurred + 259200
	active, trial := subscription("active", nil), object{"trial_end": trialEnd}
	for name, test := range map[string]struct {
		body, kind, id string
	}{
		"started":                         {event("subscription_created", active), "started", "started:sub_1"},
		"started on trial":                {event("subscription_created", subscription("in_trial", trial)), "started", "started:sub_1"},
		"to start later":                  {event("subscription_created", subscription("future", nil)), "", ""},
		"a future one starts":             {event("subscription_started", active), "started", "started:sub_1"},
		"reactivated":                     {event("subscription_reactivated", active), "started", "ev_1"},
		"a renewal":                       {event("subscription_renewed", active), "", ""},
		"a trial over":                    {event("subscription_activated", active), "", ""},
		"changed":                         {event("subscription_changed", active), "changed", "ev_1"},
		"cancellation withdrawn":          {event("subscription_scheduled_cancellation_removed", active), "changed", "ev_1"},
		"to be canceled":                  {event("subscription_cancellation_scheduled", subscription("non_renewing", nil)), "cancellation", "ev_1"},
		"canceled":                        {event("subscription_cancelled", subscription("cancelled", object{"cancelled_at": 1796119000})), "canceled", "canceled:sub_1:1796119000"},
		"trial about to end":              {event("subscription_trial_end_reminder", subscription("in_trial", trial)), "trial_ending", fmt.Sprintf("trial_ending:sub_1:%d", trialEnd)},
		"a trial reminder too late":       {event("subscription_trial_end_reminder", subscription("active", trial)), "", ""},
		"a trial reminder past the trial": {event("subscription_trial_end_reminder", subscription("in_trial", object{"trial_end": occurred - 1})), "", ""},
		"paid":                            {event("payment_succeeded", invoice("paid", "EUR", 2900, 2900, 0)), "paid", "paid:INV-1"},
		"paid in part":                    {event("payment_succeeded", invoice("payment_due", "EUR", 2900, 100, 2800)), "", ""},
		"a failed payment":                {event("payment_failed", invoice("payment_due", "EUR", 2900, 0, 2900)), "failed", "ev_1"},
		"a failure of no invoice":         {event("payment_failed", object{"transaction": object{"id": "txn_1"}}), "", ""},
		"another type":                    {event("customer_changed", active), "", ""},
		"API version 1":                   {jsontest.Edit(t, event("subscription_changed", active), jsontest.Replace("/api_version", "v1")), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, s *site) {
				reply := deliver(t, executor, basic(username, password), test.body)
				assert.Empty(t, s.sent)
				if test.kind == "" {
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, reply.GetOutcome())
					assert.Nil(t, reply.GetBusinessEvents())
					return
				}
				references := reply.GetBusinessEvents().GetNotificationReferences()
				require.Len(t, references, 1)
				assert.Equal(t, test.kind, references[0].GetKind())
				assert.Equal(t, test.id, references[0].GetDeliveryId())
				assert.Equal(t, "ada@example.com", references[0].GetPerson().GetEmail())
				assert.True(t, integrations.ValidNotificationReference(references[0]))
				assert.NotContains(t, reply.String(), "private words")
				// A retry is the same occurrence.
				again := deliver(t, executor, basic(username, password), test.body)
				assert.Empty(t, cmp.Diff(reply, again, protocmp.Transform()))
			})
		})
	}
}

func TestAuthentication(t *testing.T) {
	body := event("subscription_changed", subscription("active", nil))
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
				assert.Equal(t, test.want, deliver(t, executor, test.authorization, body).GetOutcome())
			})
		})
	}
}

// The callback holds the same as the source, so that only what is not there refuses it.
func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body := event("subscription_changed", subscription("active", nil))
	for name, settings := range map[string]map[string]string{
		"nothing saved": nil,
		"no username":   {"password": password},
		"no password":   {"username": username},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion}, Method: http.MethodPost,
					Url: "https://example.com/hook", Body: []byte(body), Settings: settings,
					Headers: []*v1.CallbackHeader{{Name: "Authorization", Values: [][]byte{[]byte(basic(settings["username"], settings["password"]))}}},
				})
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestAnUnreadableEventIsMalformed(t *testing.T) {
	whole := event("subscription_changed", subscription("active", nil))
	for name, body := range map[string]string{
		"not JSON": `event`,
		"no id":    jsontest.Edit(t, whole, jsontest.Remove("/id")),
		"no type":  jsontest.Edit(t, whole, jsontest.Remove("/event_type")),
		"no time":  jsontest.Edit(t, whole, jsontest.Remove("/occurred_at")),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := deliver(t, executor, basic(username, password), body)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, reply.GetOutcome())
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	references := deliver(t, executor, basic(username, password), body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Id: "example-test", Access: integrations.ByCredentials(credentials)},
		Reference: references[0],
	})
	require.NoError(t, err)
	return reply
}

// ofInvoice are the properties of an invoice, and more of them.
func ofInvoice(currency string, more object) object {
	properties := object{"currency": currency, "invoiceId": "INV-1", "invoiceNumber": "INV-1", "subscriptionId": "sub_1"}
	maps.Copy(properties, more)
	return properties
}

func TestAnEventIsAboutItsCustomer(t *testing.T) {
	// What was not paid of the total was credited.
	paidIn := func(currency string) string {
		return event("payment_succeeded", invoice("paid", currency, 2900, 2500, 0))
	}
	hundredths := object{"amountPaid": json.Number("25.00"), "total": json.Number("29.00")}
	for name, test := range map[string]struct {
		body, action string
		properties   object
	}{
		"a subscription": {
			event("subscription_created", subscription("active", nil)), "Subscription Started",
			object{
				"currency": "EUR", "currentPeriodEndsAt": "2026-12-02T10:00:00Z", "interval": "month", "plan": "Basic", "priceId": "basic-EUR-monthly",
				"productId": "basic", "quantity": 1, "status": "active", "subscriptionId": "sub_1", "unitAmount": json.Number("29.00"),
			},
		},
		"a payment": {
			event("payment_succeeded", invoice("paid", "EUR", 2905, 2505, 0)), "Invoice Paid",
			ofInvoice("EUR", object{"amountPaid": json.Number("25.05"), "total": json.Number("29.05")}),
		},
		"a failure without decimals": {
			event("payment_failed", invoice("payment_due", "JPY", 500, 100, 400)), "Payment Failed",
			ofInvoice("JPY", object{"amountDue": 400, "attemptCount": 2, "nextPaymentAttemptAt": "2026-12-01T11:00:00Z", "total": 500}),
		},
		"a payment in hundredths of a currency without cents":  {paidIn("UGX"), "Invoice Paid", ofInvoice("UGX", hundredths)},
		"a payment in hundredths of a unit with four decimals": {paidIn("CLF"), "Invoice Paid", ofInvoice("CLF", hundredths)},
		"a payment in a code that ISO 4217 has no more":        {paidIn("ANG"), "Invoice Paid", ofInvoice("ANG", hundredths)},
		"a payment in whole units":                             {paidIn("MGA"), "Invoice Paid", ofInvoice("MGA", object{"amountPaid": 2500, "total": 2900})},
		"a payment in an unknown currency":                     {paidIn("ZZZ"), "Invoice Paid", ofInvoice("ZZZ", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","name":"Ada Lovelace"}`)
				assert.Empty(t, items[0].GetUserId())
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(test.properties))
				assert.Equal(t, int64(occurred), items[1].GetOccurredAt().GetSeconds())
			})
		})
	}
}

func TestResolvingThePlan(t *testing.T) {
	body := event("subscription_changed", subscription("active", nil))
	for name, test := range map[string]struct {
		status int
		issue  v1.IssueKind
	}{
		"Product Catalog 1.0": {400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"forbidden":           {403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing(pricePath, test.status), func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := resolve(t, executor, body)
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Nil(t, reply.GetOperations())
			})
		})
	}
	t.Run("gone", func(t *testing.T) {
		each(t, refusing(pricePath, 404), func(t *testing.T, executor integrations.Executor, _ *site) {
			reply := resolve(t, executor, body)
			assert.Nil(t, reply.GetIssue())
			items := reply.GetOperations().GetItems()
			require.Len(t, items, 2)
			jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"currency":"EUR","currentPeriodEndsAt":"2026-12-02T10:00:00Z",
				"interval":"month","priceId":"basic-EUR-monthly","quantity":1,"status":"active","subscriptionId":"sub_1","unitAmount":29.00}`)
		})
	})
}

func TestACustomerWithoutAnEmailIsIgnored(t *testing.T) {
	body := jsontest.Edit(t, event("subscription_changed", subscription("active", nil)), jsontest.Replace("/content/customer/email", ""))
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		items := resolve(t, executor, body).GetOperations().GetItems()
		require.Len(t, items, 1)
		assert.Equal(t, "the customer has no email address", items[0].GetIgnore().GetReason())
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(chargebee.New(&http.Client{Transport: working()})))
	integrationstest.SettingsVersions(t, registry, chargebee.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: chargebee.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

func TestAPageWithoutItsList(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"empty":   {`{"list":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"missing": {`{}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site { return &site{answers: map[string]string{"/customers": test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *site) {
					page := read(t, executor, "", nil)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
				})
		})
	}
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: chargebee.ID, SettingsVersion: chargebee.SettingsVersion, Id: "other-test", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "customers", SyncMode: "all"})
			return page.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: another, Reference: deliver(t, executor, basic(username, password), event("subscription_changed", subscription("active", nil))).GetBusinessEvents().GetNotificationReferences()[0]})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, s *site) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.sent)
			})
		})
	}
}
