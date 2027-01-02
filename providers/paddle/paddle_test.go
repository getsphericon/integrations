package paddle_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/paddle"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	liveKey    = "pdl_live_apikey_example"
	sandboxKey = "pdl_sdbx_apikey_example"
	secret     = "pdl_ntfset_example_secret"
	address    = "https://example.com/hook"
	seller     = "slr_01k1e8w9df9pz73s399svdkxtg"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// account answers by method and path and keeps the requests it was sent.
type account struct {
	answers map[string]string
	status  map[string]int
	// refused is a status for one cursor.
	refused map[string]int
	// code is the error code of a status.
	code   string
	sent   []string
	bodies []string
}

func (a *account) RoundTrip(req *http.Request) (*http.Response, error) {
	auth := req.Header.Get("Authorization")
	host := map[string]string{"Bearer " + liveKey: "api.paddle.com", "Bearer " + sandboxKey: "sandbox-api.paddle.com"}[auth]
	if host == "" || req.URL.Scheme != "https" || req.URL.Host != host || req.Header.Get("Paddle-Version") != "1" {
		a.sent = append(a.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	a.sent = append(a.sent, req.Method+" "+req.URL.RequestURI())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		a.bodies = append(a.bodies, string(body))
	}
	call := req.Method + " " + req.URL.Path
	status, answer := http.StatusNotFound, `{"error":{"code":"not_found"}}`
	if known, ok := a.answers[call]; ok {
		status, answer = http.StatusOK, known
		switch req.Method {
		case http.MethodPost:
			status = http.StatusCreated
		case http.MethodDelete:
			status = http.StatusNoContent
		}
	}
	header := http.Header{}
	if set := a.status[call]; set != 0 {
		status, answer = set, jsontest.Of(object{"error": object{"code": a.code}})
		header.Set("Location", "https://example.com/elsewhere")
	}
	if set := a.refused[req.URL.Query().Get("after")]; set != 0 {
		status, answer = set, `{"error":{}}`
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func each(t *testing.T, open func() *account, run func(t *testing.T, executor integrations.Executor, a *account)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := open()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(paddle.New(&http.Client{Transport: a})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, a)
		})
	}
}

const (
	customerPath = "GET /customers/ctm_1"
	historyPath  = "GET /subscriptions/sub_1/history"

	firstCustomers   = "GET /customers?order_by=id%5BASC%5D&per_page=200"
	listDestinations = "GET /notification-settings?order_by=id%5BASC%5D&per_page=200"
)

// page is a page of a list.
func page(more bool, rows ...object) string {
	return jsontest.Of(object{"data": append([]object{}, rows...), "meta": object{"pagination": object{"has_more": more}}})
}

func permissions(names ...string) string {
	return jsontest.Of(object{"data": object{"caller": object{"permissions": names}}})
}

func working() *account {
	return &account{answers: map[string]string{
		"GET /account":               jsontest.Of(object{"data": object{"id": seller}}),
		"GET /":                      permissions("customer.read", "subscription_history.read", "notification_setting.write"),
		"GET /customers":             page(false),
		"GET /notification-settings": page(false),
		customerPath:                 `{"data":{"id":"ctm_1","email":"ada@example.com","name":"Ada Lovelace"}}`,
		historyPath:                  `{"data":[]}`,
	}}
}

// refusing is working with a status for one call.
func refusing(call string, status int) func() *account {
	return func() *account {
		a := working()
		a.status = map[string]int{call: status}
		return a
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return reply
}

func withKey(key string) map[string]string { return map[string]string{"apiKey": key} }

// topic is the one topic of a check.
func topic(t *testing.T, reply *v1.CheckConnectionResponse) *v1.ResourceAccess {
	t.Helper()
	require.Len(t, reply.GetSubscriptionTopics(), 1)
	return reply.GetSubscriptionTopics()[0]
}

func TestTheSandboxIsNamedApart(t *testing.T) {
	for name, test := range map[string]struct{ key, want string }{
		"live": {liveKey, seller}, "sandbox": {sandboxKey, seller + ":sandbox"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := check(t, executor, withKey(test.key))
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, reply.GetAccess())
				assert.Equal(t, test.want, reply.GetAccountId())
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, topic(t, reply).GetAvailability())
			})
		})
	}
}

func TestARefusedConnection(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		key, call string
		status    int
		access    v1.CheckState
		issue     v1.IssueKind
		sent      []string
	}{
		"a legacy key":  {"0123456789abcdef", "", 0, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, nil},
		"a refused key": {liveKey, "GET /account", 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{"GET /account"}},
		"no customers read": {liveKey, "GET /customers", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
			[]string{"GET /account", "GET /customers?per_page=1"}},
		"throttled": {liveKey, "GET /account", 429, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{"GET /account"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing(test.call, test.status), func(t *testing.T, executor integrations.Executor, a *account) {
				reply := check(t, executor, withKey(test.key))
				assert.Equal(t, test.access, reply.GetAccess())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Empty(t, reply.GetAccountId())
				assert.Equal(t, test.sent, a.sent)
			})
		})
	}
}

func TestAKeyWithoutNotificationsStillConnects(t *testing.T) {
	each(t, refusing("GET /notification-settings", 403), func(t *testing.T, executor integrations.Executor, _ *account) {
		reply := check(t, executor, withKey(liveKey))
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, reply.GetAccess())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, topic(t, reply).GetAvailability())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, topic(t, reply).GetIssue().GetKind())
	})
}

func TestAKeyThatCannotTurnTheTopicOnStillImports(t *testing.T) {
	for name, held := range map[string][]string{
		"no history read":       {"notification_setting.write"},
		"no destinations write": {"subscription_history.read", "notification_setting.read"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.answers["GET /"] = permissions(held...)
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := check(t, executor, withKey(liveKey))
				assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, reply.GetAccess())
				assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, topic(t, reply).GetAvailability())
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, topic(t, reply).GetIssue().GetKind())
			})
		})
	}
}

// Paddle answers 403 for a key it does not know too.
func TestARefusedKeyIsToldFromAMissingPermission(t *testing.T) {
	invalid, denied := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	created := event("subscription.created", subscription("active", nil))
	calls := map[string]func(t *testing.T, executor integrations.Executor) *v1.Issue{
		"check": func(t *testing.T, executor integrations.Executor) *v1.Issue {
			return check(t, executor, withKey(liveKey)).GetIssue()
		},
		"import": func(t *testing.T, executor integrations.Executor) *v1.Issue { return read(t, executor, "").GetIssue() },
		"resolve": func(t *testing.T, executor integrations.Executor) *v1.Issue {
			return resolve(t, executor, created).GetIssue()
		},
		"topic": func(t *testing.T, executor integrations.Executor) *v1.Issue {
			return subscribe(t, executor, true).GetIssue()
		},
	}
	for code, issue := range map[string]v1.IssueKind{
		"invalid_token": invalid, "authentication_malformed": invalid, "authentication_missing": invalid, "forbidden": denied,
	} {
		for name, call := range calls {
			t.Run(code+"/"+name, func(t *testing.T) {
				each(t, func() *account {
					a := working()
					a.code = code
					a.status = map[string]int{
						"GET /account": 403, "GET /customers": 403, customerPath: 403, "GET /notification-settings": 403,
					}
					return a
				}, func(t *testing.T, executor integrations.Executor, _ *account) {
					assert.Equal(t, issue, call(t, executor).GetKind())
				})
			})
		}
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(withKey(liveKey))}, StreamId: "customers", SyncMode: "all",
		Checkpoint: []byte(checkpoint),
	})
	require.NoError(t, err)
	return page
}

func TestCustomersAreImportedByPagesWithTheirAnswer(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"GET /customers": page(true,
			object{"id": "ctm_2", "email": "ada@example.com", "name": "Ada Lovelace", "locale": "en", "marketing_consent": true},
			object{"id": "ctm_3", "email": "bob@example.com", "name": nil, "locale": "en", "marketing_consent": false},
		)}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		page := read(t, executor, "ctm_1")
		assert.False(t, page.GetComplete())
		assert.Equal(t, "ctm_3", string(page.GetCheckpoint()))
		assert.Equal(t, []string{"GET /customers?after=ctm_1&order_by=id%5BASC%5D&per_page=200"}, a.sent)
		var got []*v1.Customer
		for _, operation := range page.GetOperations() {
			got = append(got, operation.GetCustomer())
		}
		assert.Empty(t, cmp.Diff([]*v1.Customer{
			{
				ExternalId: "ctm_2", Email: "ada@example.com", Locale: "en",
				Properties:        map[string]*structpb.Value{"custom.name": structpb.NewStringValue("Ada Lovelace")},
				EmailSubscription: &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED},
			},
			{ExternalId: "ctm_3", Email: "bob@example.com", Locale: "en"},
		}, got, protocmp.Transform()))
	})
}

func TestPagesEndRefuseAndStartOver(t *testing.T) {
	t.Run("the end", func(t *testing.T) {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
			page := read(t, executor, "")
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
		})
	})
	t.Run("refused", func(t *testing.T) {
		each(t, refusing("GET /customers", 403), func(t *testing.T, executor integrations.Executor, _ *account) {
			page := read(t, executor, "")
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, page.GetIssue().GetKind())
			assert.False(t, page.GetComplete())
		})
	})
	t.Run("a refused cursor", func(t *testing.T) {
		each(t, func() *account {
			a := working()
			a.refused = map[string]int{"gone": 400}
			return a
		}, func(t *testing.T, executor integrations.Executor, a *account) {
			assert.True(t, read(t, executor, "gone").GetComplete())
			assert.Equal(t, []string{"GET /customers?after=gone&order_by=id%5BASC%5D&per_page=200", firstCustomers}, a.sent)
		})
	})
}

func digest(key string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "%d:%s", at.Unix(), body)
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func header(key string, at time.Time, body string) string {
	return fmt.Sprintf("ts=%d;h1=%s", at.Unix(), digest(key, at, body))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Paddle-Signature", Values: [][]byte{[]byte(signature)}}},
	})
	require.NoError(t, err)
	return reply
}

func event(eventType string, data any) string {
	return jsontest.Of(object{
		"event_id": "evt_1", "event_type": eventType, "occurred_at": "2026-12-01T10:00:00.123456Z", "notification_id": "ntf_1", "data": data,
	})
}

// subscription shows the change that is scheduled for it, if there is one.
func subscription(status string, scheduled object) object {
	return object{
		"id": "sub_1", "status": status, "customer_id": "ctm_1", "currency_code": "EUR",
		"current_billing_period": object{"starts_at": "2026-12-01T10:00:00Z", "ends_at": "2027-01-01T10:00:00Z"},
		"scheduled_change":       scheduled,
		"items": list{object{
			"quantity": 2, "recurring": true, "trial_dates": object{"ends_at": "2026-12-08T10:00:00Z"},
			"price": object{
				"id": "pri_1", "unit_price": object{"amount": "2900", "currency_code": "EUR"}, "billing_cycle": object{"interval": "month", "frequency": 1},
			},
			"product": object{"id": "pro_1", "name": "Pro"},
		}},
	}
}

var scheduled = object{"action": "cancel", "effective_at": "2027-01-01T10:00:00Z"}

// transaction is of the total, of which credit leaves grand to pay.
func transaction(total, grand, currency string) object {
	return object{
		"id": "txn_1", "customer_id": "ctm_1", "subscription_id": "sub_1", "currency_code": currency, "origin": "subscription_recurring",
		"invoice_number": "123-10001", "details": object{"totals": object{"total": total, "grand_total": grand}},
		"payments": list{object{"status": "error", "error_code": "declined"}, object{"status": "error"}, object{"status": "captured"}},
	}
}

func TestWhichEventsAreReported(t *testing.T) {
	failed := event("transaction.payment_failed", transaction("2900", "2900", "EUR"))
	for name, test := range map[string]struct {
		body, kind, id string
	}{
		"started":            {event("subscription.created", subscription("active", nil)), "started", "started:sub_1"},
		"started on trial":   {event("subscription.created", subscription("trialing", nil)), "started", "started:sub_1"},
		"canceled":           {event("subscription.canceled", subscription("canceled", nil)), "canceled", "canceled:sub_1"},
		"updated":            {event("subscription.updated", subscription("active", nil)), "changed", "evt_1"},
		"updated to the end": {event("subscription.updated", subscription("canceled", nil)), "", ""},
		"paid":               {event("transaction.completed", transaction("2900", "2900", "EUR")), "paid", "paid:txn_1"},
		"nothing asked":      {event("transaction.completed", transaction("0", "0", "EUR")), "", ""},
		"paid by credit":     {event("transaction.completed", transaction("2900", "0", "EUR")), "paid", "paid:txn_1"},
		"a failed payment":   {failed, "failed", "evt_1"},
		"no customer":        {jsontest.Edit(t, failed, jsontest.Replace("/data/customer_id", nil)), "", ""},
		"another type":       {event("customer.created", object{"id": "ctm_1"}), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := deliver(t, executor, header(secret, time.Now(), test.body), test.body)
				assert.Empty(t, a.sent)
				if test.kind == "" {
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, reply.GetOutcome())
					assert.Nil(t, reply.GetBusinessEvents())
					return
				}
				references := reply.GetBusinessEvents().GetNotificationReferences()
				require.Len(t, references, 1)
				assert.Equal(t, test.kind, references[0].GetKind())
				assert.Equal(t, test.id, references[0].GetDeliveryId())
				assert.Nil(t, references[0].GetPerson())
				assert.True(t, integrations.ValidNotificationReference(references[0]))
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	body := event("subscription.created", subscription("active", nil))
	now := time.Now()
	verified, forged := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signature string
		want      v1.CallbackOutcome
	}{
		"signed":         {header(secret, now, body), verified},
		"while rolled":   {header("old", now, body) + ";h1=" + digest(secret, now, body), verified},
		"another secret": {header("other", now, body), forged},
		"another body":   {header(secret, now, body+" "), forged},
		"replayed later": {header(secret, now.Add(-6*time.Minute), body), forged},
		"unsigned":       {"", forged},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				assert.Equal(t, test.want, deliver(t, executor, test.signature, body).GetOutcome())
			})
		})
	}
}

// The body is signed with the empty key, which is what a secret that is not there would check it with.
func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body := event("subscription.created", subscription("active", nil))
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
		reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion}, Method: http.MethodPost, Url: address,
			Body:    []byte(body),
			Headers: []*v1.CallbackHeader{{Name: "Paddle-Signature", Values: [][]byte{[]byte(header("", time.Now(), body))}}},
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
		assert.Nil(t, reply.GetBusinessEvents())
	})
}

func TestAnUnreadableNotificationIsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":             `event`,
		"no subscription":      event("subscription.created", "sub_1"),
		"no total":             event("transaction.completed", transaction("x", "2900", "EUR")),
		"no total left to pay": event("transaction.completed", transaction("2900", "x", "EUR")),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := deliver(t, executor, header(secret, time.Now(), body), body)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, reply.GetOutcome())
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	references := deliver(t, executor, header(secret, time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(withKey(liveKey))},
		Reference: references[0],
	})
	require.NoError(t, err)
	return reply
}

func TestAnEventIsAboutItsCustomer(t *testing.T) {
	for name, test := range map[string]struct {
		body, action, id string
		properties       object
	}{
		"a trial": {
			event("subscription.created", subscription("trialing", nil)), "Subscription Started", "started:sub_1",
			object{
				"currency": "EUR", "currentPeriodEndsAt": "2027-01-01T10:00:00Z", "interval": "month", "plan": "Pro", "priceId": "pri_1",
				"productId": "pro_1", "quantity": 2, "status": "trialing", "subscriptionId": "sub_1", "trialEndsAt": "2026-12-08T10:00:00Z",
				"unitAmount": json.Number("29.00"),
			},
		},
		"a payment": {
			event("transaction.completed", transaction("2905", "2505", "EUR")), "Invoice Paid", "paid:txn_1",
			object{
				"amountPaid": json.Number("25.05"), "billingReason": "subscription_cycle", "currency": "EUR", "invoiceId": "txn_1",
				"invoiceNumber": "123-10001", "subscriptionId": "sub_1", "total": json.Number("29.05"),
			},
		},
		"a failure without decimals": {
			event("transaction.payment_failed", transaction("500", "400", "JPY")), "Payment Failed", "evt_1",
			object{
				"amountDue": 400, "attemptCount": 2, "billingReason": "subscription_cycle", "currency": "JPY", "invoiceId": "txn_1",
				"invoiceNumber": "123-10001", "subscriptionId": "sub_1", "total": 500,
			},
		},
		"a payment in an unknown currency": {
			event("transaction.completed", transaction("2905", "2905", "ZZZ")), "Invoice Paid", "paid:txn_1",
			object{
				"billingReason": "subscription_cycle", "currency": "ZZZ", "invoiceId": "txn_1", "invoiceNumber": "123-10001", "subscriptionId": "sub_1",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","name":"Ada Lovelace"}`)
				assert.Empty(t, items[0].GetUserId())
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				assert.Equal(t, test.id, items[1].GetMessageId())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), jsontest.Of(test.properties))
			})
		})
	}
}

// entry is one of the history of the update's day, with the detail of the action.
func entry(group, at string, detail object) object {
	return object{"group_id": group, "occurred_at": "2026-12-01T" + at + "Z", "detail": detail}
}

const unchanged = "the update changed no plan and no cancellation"

func TestAnUpdateIsToldByTheHistory(t *testing.T) {
	var (
		item           = object{"action": "subscription_item_added"}
		cancelAdded    = object{"action": "subscription_scheduled_change_added", "scheduled_change": object{"action": "cancel"}}
		cancelRemoved  = object{"action": "subscription_scheduled_change_removed", "scheduled_change": object{"action": "cancel"}}
		pauseRemoved   = object{"action": "subscription_scheduled_change_removed", "scheduled_change": object{"action": "pause"}}
		cancelAtTheEnd = object{"action": "subscription_canceled", "effective_from": "next_billing_period"}

		added     = entry("subhisgrp_2", "10:00:00", item)
		earlier   = entry("subhisgrp_2", "09:59:30", item)
		canceling = entry("subhisgrp_4", "10:00:00", cancelAdded)
		before    = entry("subhisgrp_4", "09:59:30", cancelAdded)
		logged    = entry("subhisgrp_4", "10:00:00", cancelAtTheEnd)
		withdrawn = entry("subhisgrp_1", "10:00:00", cancelRemoved)
		resumed   = entry("subhisgrp_3", "10:00:00", pauseRemoved)
		renewed   = entry("subhisgrp_5", "10:00:00", object{"action": "subscription_renewed"})
	)
	for name, test := range map[string]struct {
		entries    []object
		scheduled  object
		action, id string
	}{
		"a renewal":                    {[]object{renewed}, nil, "", ""},
		"nothing recorded long ago":    {nil, nil, "", ""},
		"another plan":                 {[]object{added}, nil, "Subscription Changed", "changed:subhisgrp_2"},
		"another plan while leaving":   {[]object{added}, scheduled, "Subscription Changed", "changed:subhisgrp_2"},
		"to be canceled":               {[]object{canceling}, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"canceled at the period's end": {[]object{logged}, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"written both ways":            {[]object{logged, canceling}, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		// The history is listed newest first.
		"canceled after another plan":   {[]object{canceling, earlier}, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"another plan after canceling":  {[]object{added, before}, scheduled, "Subscription Changed", "changed:subhisgrp_2"},
		"a later update of one leaving": {[]object{renewed}, scheduled, "", ""},
		"a plan change that follows":    {[]object{entry("subhisgrp_6", "10:00:03", item), renewed}, nil, "", ""},
		"an entry dated a little late":  {[]object{entry("subhisgrp_6", "10:00:01", item)}, nil, "Subscription Changed", "changed:subhisgrp_6"},
		"the cancellation withdrawn":    {[]object{withdrawn}, nil, "Subscription Changed", "changed:subhisgrp_1"},
		"a scheduled pause withdrawn":   {[]object{resumed}, nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.answers[historyPath] = jsontest.Of(object{"data": append([]object{}, test.entries...)})
				return a
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				items := resolve(t, executor, event("subscription.updated", subscription("active", test.scheduled))).GetOperations().GetItems()
				history := historyPath + "?occurred_at%5BGTE%5D=2026-12-01T09%3A59%3A00Z&occurred_at%5BLTE%5D=2026-12-01T10%3A00%3A05Z&per_page=50"
				if test.action == "" {
					assert.Equal(t, []string{history}, a.sent)
					require.Len(t, items, 1)
					assert.Equal(t, unchanged, items[0].GetIgnore().GetReason())
					return
				}
				assert.Equal(t, []string{history, customerPath}, a.sent)
				require.Len(t, items, 2)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				assert.Equal(t, test.id, items[1].GetMessageId())
			})
		})
	}
}

// The history may trail the notification: an update is read again while no entry is dated near it, and
// only for as long as a caller retries.
func TestAHistoryNotYetWritten(t *testing.T) {
	again := v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	for name, test := range map[string]struct {
		age    time.Duration
		before time.Duration
		issue  v1.IssueKind
	}{
		"nothing yet":                      {0, -1, again},
		"only an earlier entry":            {0, 40 * time.Second, again},
		"an entry of the update":           {0, 0, 0},
		"nothing after the caller's wait":  {5 * time.Minute, -1, 0},
		"earlier only after the same wait": {5 * time.Minute, 40 * time.Second, 0},
	} {
		t.Run(name, func(t *testing.T) {
			at := time.Now().UTC().Add(-test.age)
			body := jsontest.Edit(t, event("subscription.updated", subscription("active", nil)),
				jsontest.Replace("/occurred_at", at.Format(time.RFC3339Nano)))
			each(t, func() *account {
				a := working()
				if test.before >= 0 {
					a.answers[historyPath] = jsontest.Of(object{"data": list{object{
						"group_id": "subhisgrp_5", "occurred_at": at.Add(-test.before).Format(time.RFC3339Nano),
						"detail": object{"action": "subscription_payment_method_updated"},
					}}})
				}
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := resolve(t, executor, body)
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				items := reply.GetOperations().GetItems()
				if test.issue != 0 {
					assert.Empty(t, items)
					return
				}
				require.Len(t, items, 1)
				assert.Equal(t, unchanged, items[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestAnEventThatCannotBeResolved(t *testing.T) {
	created, updated := event("subscription.created", subscription("active", nil)), event("subscription.updated", subscription("active", nil))
	for name, test := range map[string]struct {
		body, call string
		status     int
		ignored    v1.NotificationIgnoreReason
		issue      v1.IssueKind
	}{
		"no customer":     {created, customerPath, 404, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, 0},
		"a refused key":   {created, customerPath, 401, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a lost read":     {created, customerPath, 403, 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no history read": {updated, historyPath, 403, 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing(test.call, test.status), func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := resolve(t, executor, test.body)
				assert.Equal(t, test.ignored, reply.GetIgnored())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Nil(t, reply.GetOperations())
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(withKey(liveKey))}, TopicId: "billing", Url: address,
		Active: active,
	})
	require.NoError(t, err)
	return reply
}

const (
	first  = "ntfset_01gkpjp8bkm3tm53kdgkx6sms7"
	second = "ntfset_01gkpjp8bkm3tm53kdgkx6sms8"
)

// eventTypes are those the adapter reads.
var eventTypes = []string{
	"subscription.created", "subscription.updated", "subscription.canceled", "transaction.completed", "transaction.payment_failed",
}

// destination is one of the events. The first is signed with secret and another with a secret of its own.
func destination(id string, active bool, url, traffic string, events ...string) object {
	signed := secret
	if id != first {
		signed = "pdl_ntfset_another_secret"
	}
	named := lo.Map(events, func(event string, _ int) object { return object{"name": event} })
	return object{
		"id": id, "type": "url", "destination": url, "active": active, "endpoint_secret_key": signed, "traffic_source": traffic, "subscribed_events": named,
	}
}

func TestTheDestinationIsKeptAtTheAddress(t *testing.T) {
	kept := destination(first, true, address, "platform", eventTypes...)
	made := object{
		"description": "Sphericon", "type": "url", "destination": address, "subscribed_events": eventTypes, "traffic_source": "platform",
	}
	create, remove := "POST /notification-settings", "DELETE /notification-settings/"
	for name, test := range map[string]struct {
		listed []object
		active bool
		sent   []string
		bodies []object
	}{
		"made": {
			[]object{destination(second, true, "https://example.com/other", "platform", eventTypes...)}, true, []string{create}, []object{made},
		},
		"kept, and a second one removed": {
			[]object{kept, destination(second, true, address, "platform", eventTypes...)}, true, []string{remove + second}, nil,
		},
		"activated": {
			[]object{destination(first, false, address, "platform", eventTypes...)}, true,
			[]string{"PATCH /notification-settings/" + first}, []object{{"active": true}},
		},
		"simulations too": {
			[]object{destination(second, true, address, "all", eventTypes...)}, true, []string{create, remove + second}, []object{made},
		},
		"removed": {[]object{kept}, false, []string{remove + first}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				return &account{answers: map[string]string{
					"GET /notification-settings":            page(false, test.listed...),
					create:                                  jsontest.Of(object{"data": kept}),
					"PATCH /notification-settings/" + first: `{}`,
					remove + first:                          ``,
					remove + second:                         ``,
				}}
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := subscribe(t, executor, test.active)
				assert.Nil(t, reply.GetIssue())
				if test.active {
					assert.Equal(t, map[string]string{"signingSecret": secret}, reply.GetVerificationSettings())
				} else {
					assert.Empty(t, reply.GetVerificationSettings())
				}
				assert.Equal(t, append([]string{listDestinations}, test.sent...), a.sent)
				require.Len(t, a.bodies, len(test.bodies))
				for i, body := range test.bodies {
					jsontest.Same(t, []byte(a.bodies[i]), jsontest.Of(body))
				}
			})
		})
	}
}

// Another destination of the address may take the room that the kept one needs to be active.
func TestADestinationThatCannotBeActivatedIsTriedOnceMore(t *testing.T) {
	partial := destination(second, true, address, "platform",
		"subscription.created", "subscription.updated", "subscription.canceled", "transaction.payment_failed")
	patch, remove := "PATCH /notification-settings/"+first, "DELETE /notification-settings/"+second
	each(t, func() *account {
		return &account{answers: map[string]string{
			"GET /notification-settings": page(false, destination(first, false, address, "platform", eventTypes...), partial),
			remove:                       ``,
		}, status: map[string]int{patch: 400}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		reply := subscribe(t, executor, true)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, reply.GetIssue().GetKind())
		assert.Equal(t, []string{listDestinations, patch, remove, patch}, a.sent)
	})
}

func TestARefusedSubscription(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		issue  v1.IssueKind
	}{
		"not taken":     {400, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"no permission": {403, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing("POST /notification-settings", test.status), func(t *testing.T, executor integrations.Executor, a *account) {
				reply := subscribe(t, executor, true)
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Empty(t, reply.GetVerificationSettings())
				assert.Equal(t, []string{listDestinations, "POST /notification-settings"}, a.sent)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(paddle.New(&http.Client{Transport: working()})))
	integrationstest.SettingsVersions(t, registry, paddle.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

func TestAPageWithoutItsCustomersIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"empty":   {page(false), v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"missing": {`{"meta":{"pagination":{"has_more":false}}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account { return &account{answers: map[string]string{"GET /customers": test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *account) {
					page := read(t, executor, "")
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
				})
		})
	}
}
