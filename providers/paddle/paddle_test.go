package paddle_test

import (
	"crypto/hmac"
	"crypto/sha256"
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
	"github.com/getsphericon/integrations/providers/paddle"
)

const (
	liveKey    = "pdl_live_apikey_example"
	sandboxKey = "pdl_sdbx_apikey_example"
	secret     = "pdl_ntfset_example_secret"
	address    = "https://example.com/hook"
	seller     = "slr_01k1e8w9df9pz73s399svdkxtg"
)

// account answers by method and path and keeps the requests it was sent.
type account struct {
	answers map[string]string
	status  map[string]int
	// refused is a status for one cursor.
	refused map[string]int
	// code is the error code of a status.
	code string
	sent []string
}

func (a *account) RoundTrip(req *http.Request) (*http.Response, error) {
	auth := req.Header.Get("Authorization")
	host := map[string]string{"Bearer " + liveKey: "api.paddle.com", "Bearer " + sandboxKey: "sandbox-api.paddle.com"}[auth]
	if host == "" || req.URL.Host != host || req.Header.Get("Paddle-Version") != "1" {
		return nil, fmt.Errorf("unexpected request")
	}
	a.sent = append(a.sent, req.Method+" "+req.URL.RequestURI())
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
		status, answer = set, `{"error":{"code":"`+a.code+`"}}`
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
			if err := registry.Register(paddle.New(&http.Client{Transport: a})); err != nil {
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

const (
	customerPath = "GET /customers/ctm_1"
	historyPath  = "GET /subscriptions/sub_1/history"
)

func working() *account {
	return &account{answers: map[string]string{
		"GET /account":               `{"data":{"id":"` + seller + `"}}`,
		"GET /":                      `{"data":{"caller":{"permissions":["customer.read","subscription_history.read","notification_setting.write"]}}}`,
		"GET /customers":             `{"data":[],"meta":{"pagination":{"has_more":false}}}`,
		"GET /notification-settings": `{"data":[],"meta":{"pagination":{"has_more":false}}}`,
		customerPath:                 `{"data":{"id":"ctm_1","email":"ada@example.com","name":"Ada Lovelace"}}`,
		historyPath:                  `{"data":[]}`,
	}}
}

func check(t *testing.T, executor integrations.Executor, key string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Access: integrations.ByCredentials(map[string]string{"apiKey": key})},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestTheSandboxIsNamedApart(t *testing.T) {
	for key, want := range map[string]string{liveKey: seller, sandboxKey: seller + ":sandbox"} {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
			reply := check(t, executor, key)
			if reply.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || reply.GetAccountId() != want ||
				reply.GetSubscriptionTopics()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("check = %v", reply)
			}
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
	}{
		"a legacy key":      {"0123456789abcdef", "", 0, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a refused key":     {liveKey, "GET /account", 401, unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no customers read": {liveKey, "GET /customers", 403, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":         {liveKey, "GET /account", 429, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.status = map[string]int{test.call: test.status}
				return a
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				if reply := check(t, executor, test.key); reply.GetAccess() != test.access || reply.GetIssue().GetKind() != test.issue || reply.GetAccountId() != "" {
					t.Errorf("check = %v", reply)
				}
				if len(a.sent) > 2 {
					t.Errorf("sent %v", a.sent)
				}
			})
		})
	}
}

func TestAKeyWithoutNotificationsStillConnects(t *testing.T) {
	each(t, func() *account {
		a := working()
		a.status = map[string]int{"GET /notification-settings": 403}
		return a
	}, func(t *testing.T, executor integrations.Executor, _ *account) {
		reply := check(t, executor, liveKey)
		if reply.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || reply.GetSubscriptionTopics()[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("check = %v", reply)
		}
	})
}

func TestAKeyThatCannotTurnTheTopicOnStillImports(t *testing.T) {
	for _, permissions := range []string{`"notification_setting.write"`, `"subscription_history.read","notification_setting.read"`} {
		each(t, func() *account {
			a := working()
			a.answers["GET /"] = `{"data":{"caller":{"permissions":[` + permissions + `]}}}`
			return a
		}, func(t *testing.T, executor integrations.Executor, _ *account) {
			reply := check(t, executor, liveKey)
			if reply.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || reply.GetSubscriptionTopics()[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Errorf("check = %v", reply)
			}
		})
	}
}

// Paddle answers 403 for a key it does not know too.
func TestARefusedKeyIsToldFromAMissingPermission(t *testing.T) {
	invalid, denied := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	for code, issue := range map[string]v1.IssueKind{
		"invalid_token": invalid, "authentication_malformed": invalid, "authentication_missing": invalid, "forbidden": denied,
	} {
		each(t, func() *account {
			a := working()
			a.code = code
			a.status = map[string]int{
				"GET /account": 403, "GET /customers": 403, customerPath: 403, "GET /notification-settings": 403,
			}
			return a
		}, func(t *testing.T, executor integrations.Executor, _ *account) {
			created := event("subscription.created", subscription("active", ""))
			for call, got := range map[string]v1.IssueKind{
				"check": check(t, executor, liveKey).GetIssue().GetKind(), "import": read(t, executor, "").GetIssue().GetKind(),
				"resolve": resolve(t, executor, created).GetIssue().GetKind(), "topic": subscribe(t, executor, true).GetIssue().GetKind(),
			} {
				if got != issue {
					t.Errorf("%s of %s = %v", call, code, got)
				}
			}
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})}, StreamId: "customers", SyncMode: "all",
		Checkpoint: []byte(checkpoint),
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestCustomersAreImportedByPagesWithTheirAnswer(t *testing.T) {
	each(t, func() *account {
		return &account{answers: map[string]string{"GET /customers": `{"data":[
			{"id":"ctm_2","email":"ada@example.com","name":"Ada Lovelace","locale":"en","marketing_consent":true},
			{"id":"ctm_3","email":"bob@example.com","name":null,"locale":"en","marketing_consent":false}],
			"meta":{"pagination":{"has_more":true}}}`}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		page := read(t, executor, "ctm_1")
		if page.GetComplete() || string(page.GetCheckpoint()) != "ctm_3" || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		if !slices.Equal(a.sent, []string{"GET /customers?after=ctm_1&order_by=id%5BASC%5D&per_page=200"}) {
			t.Errorf("sent %v", a.sent)
		}
		first, second := page.GetOperations()[0].GetCustomer(), page.GetOperations()[1].GetCustomer()
		if first.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED || second.GetEmailSubscription() != nil {
			t.Errorf("customers = %v, %v", first, second)
		}
	})
}

func TestPagesEndRefuseAndStartOver(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		200: v1.IssueKind_ISSUE_KIND_UNSPECIFIED, 403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
	} {
		each(t, func() *account {
			a := working()
			if status != 200 {
				a.status = map[string]int{"GET /customers": status}
			}
			return a
		}, func(t *testing.T, executor integrations.Executor, _ *account) {
			if page := read(t, executor, ""); page.GetIssue().GetKind() != issue || page.GetComplete() != (status == 200) {
				t.Errorf("page = %v", page)
			}
		})
	}
	each(t, func() *account {
		a := working()
		a.refused = map[string]int{"gone": 400}
		return a
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		if page := read(t, executor, "gone"); !page.GetComplete() || len(a.sent) != 2 {
			t.Errorf("page = %v after %v", page, a.sent)
		}
	})
}

func header(key string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "%d:%s", at.Unix(), body)
	return fmt.Sprintf("ts=%d;h1=%x", at.Unix(), mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: map[string]string{"signingSecret": secret},
		Headers:  []*v1.CallbackHeader{{Name: "Paddle-Signature", Values: [][]byte{[]byte(signature)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func event(eventType, data string) string {
	return fmt.Sprintf(`{"event_id":"evt_1","event_type":%q,"occurred_at":"2026-12-01T10:00:00.123456Z","notification_id":"ntf_1","data":%s}`, eventType, data)
}

func subscription(status, more string) string {
	return fmt.Sprintf(`{"id":"sub_1","status":%q,"customer_id":"ctm_1","currency_code":"EUR",
		"current_billing_period":{"starts_at":"2026-12-01T10:00:00Z","ends_at":"2027-01-01T10:00:00Z"},%s
		"items":[{"quantity":2,"recurring":true,"trial_dates":{"ends_at":"2026-12-08T10:00:00Z"},
		"price":{"id":"pri_1","unit_price":{"amount":"2900","currency_code":"EUR"},"billing_cycle":{"interval":"month","frequency":1}},
		"product":{"id":"pro_1","name":"Pro"}}]}`, status, more)
}

const scheduled = `"scheduled_change":{"action":"cancel","effective_at":"2027-01-01T10:00:00Z"},`

func transaction(grand, currency, customer string) string {
	return fmt.Sprintf(`{"id":"txn_1","customer_id":%s,"subscription_id":"sub_1","currency_code":%q,"origin":"subscription_recurring",
		"invoice_number":"123-10001","details":{"totals":{"total":%q,"grand_total":%q}},
		"payments":[{"status":"error","error_code":"declined"},{"status":"error"},{"status":"captured"}]}`, customer, currency, grand, grand)
}

func TestWhichEventsAreReported(t *testing.T) {
	for name, test := range map[string]struct {
		body, kind, id string
	}{
		"started":            {event("subscription.created", subscription("active", "")), "started", "started:sub_1"},
		"started on trial":   {event("subscription.created", subscription("trialing", "")), "started", "started:sub_1"},
		"canceled":           {event("subscription.canceled", subscription("canceled", "")), "canceled", "canceled:sub_1"},
		"updated":            {event("subscription.updated", subscription("active", "")), "changed", "evt_1"},
		"updated to the end": {event("subscription.updated", subscription("canceled", "")), "", ""},
		"paid":               {event("transaction.completed", transaction("2900", "EUR", `"ctm_1"`)), "paid", "paid:txn_1"},
		"nothing asked":      {event("transaction.completed", transaction("0", "EUR", `"ctm_1"`)), "", ""},
		"paid by credit": {event("transaction.completed", strings.Replace(transaction("2900", "EUR", `"ctm_1"`),
			`"grand_total":"2900"`, `"grand_total":"0"`, 1)), "paid", "paid:txn_1"},
		"a failed payment": {event("transaction.payment_failed", transaction("2900", "EUR", `"ctm_1"`)), "failed", "evt_1"},
		"no customer":      {event("transaction.payment_failed", transaction("2900", "EUR", "null")), "", ""},
		"another type":     {event("customer.created", `{"id":"ctm_1"}`), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				reply := deliver(t, executor, header(secret, time.Now(), test.body), test.body)
				if test.kind == "" {
					if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
						t.Errorf("reply = %v", reply)
					}
					return
				}
				references := reply.GetBusinessEvents().GetNotificationReferences()
				if len(references) != 1 || references[0].GetKind() != test.kind || references[0].GetDeliveryId() != test.id ||
					references[0].GetPerson() != nil || !integrations.ValidNotificationReference(references[0]) {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	body := event("subscription.created", subscription("active", ""))
	now := time.Now()
	verified, forged := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signature string
		want      v1.CallbackOutcome
	}{
		"signed":         {header(secret, now, body), verified},
		"while rolled":   {header("old", now, body) + ";h1=" + strings.Split(header(secret, now, body), "h1=")[1], verified},
		"another secret": {header("other", now, body), forged},
		"another body":   {header(secret, now, body+" "), forged},
		"replayed later": {header(secret, now.Add(-6*time.Minute), body), forged},
		"unsigned":       {"", forged},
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

func TestAnUnreadableNotificationIsMalformed(t *testing.T) {
	for _, body := range []string{`event`, event("subscription.created", `"sub_1"`), event("transaction.completed", transaction("x", "EUR", `"ctm_1"`))} {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
			if reply := deliver(t, executor, header(secret, time.Now(), body), body); reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
				t.Errorf("outcome = %v", reply.GetOutcome())
			}
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, header(secret, time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()[0]
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})},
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
		"a trial": {
			event("subscription.created", subscription("trialing", "")), "Subscription Started",
			`{"currency":"EUR","currentPeriodEndsAt":"2027-01-01T10:00:00Z","interval":"month","plan":"Pro","priceId":"pri_1",` +
				`"productId":"pro_1","quantity":2,"status":"trialing","subscriptionId":"sub_1","trialEndsAt":"2026-12-08T10:00:00Z","unitAmount":29.00}`,
		},
		"a payment": {
			event("transaction.completed", transaction("2905", "EUR", `"ctm_1"`)), "Invoice Paid",
			`{"amountPaid":29.05,"billingReason":"subscription_cycle","currency":"EUR","invoiceId":"txn_1","invoiceNumber":"123-10001",` +
				`"subscriptionId":"sub_1","total":29.05}`,
		},
		"a failure without decimals": {
			event("transaction.payment_failed", transaction("500", "JPY", `"ctm_1"`)), "Payment Failed",
			`{"amountDue":500,"attemptCount":2,"billingReason":"subscription_cycle","currency":"JPY","invoiceId":"txn_1",` +
				`"invoiceNumber":"123-10001","subscriptionId":"sub_1","total":500}`,
		},
		"a payment in an unknown currency": {
			event("transaction.completed", transaction("2905", "ZZZ", `"ctm_1"`)), "Invoice Paid",
			`{"billingReason":"subscription_cycle","currency":"ZZZ","invoiceId":"txn_1","invoiceNumber":"123-10001","subscriptionId":"sub_1"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *account) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				track := items[1]
				if string(items[0].GetIdentify().GetTraitsJson()) != `{"email":"ada@example.com","name":"Ada Lovelace"}` ||
					items[0].GetUserId() != "" || track.GetTrack().GetAction() != test.action ||
					string(track.GetTrack().GetPropertiesJson()) != test.properties || track.GetMessageId() == "" {
					t.Errorf("items = %v\n%s", items, track.GetTrack().GetPropertiesJson())
				}
			})
		})
	}
}

// entry is one of the history of the update's day. more is added to its detail.
func entry(group, action, more, at string) string {
	return fmt.Sprintf(`{"group_id":%q,"occurred_at":"2026-12-01T%sZ","detail":{"action":%q%s}}`, group, at, action, more)
}

const (
	cancelChange = `,"scheduled_change":{"action":"cancel"}`
	pauseChange  = `,"scheduled_change":{"action":"pause"}`
	atPeriodEnd  = `,"effective_from":"next_billing_period"`
)

func TestAnUpdateIsToldByTheHistory(t *testing.T) {
	var (
		added     = entry("subhisgrp_2", "subscription_item_added", "", "10:00:00")
		earlier   = entry("subhisgrp_2", "subscription_item_added", "", "09:59:30")
		canceling = entry("subhisgrp_4", "subscription_scheduled_change_added", cancelChange, "10:00:00")
		before    = entry("subhisgrp_4", "subscription_scheduled_change_added", cancelChange, "09:59:30")
		logged    = entry("subhisgrp_4", "subscription_canceled", atPeriodEnd, "10:00:00")
		withdrawn = entry("subhisgrp_1", "subscription_scheduled_change_removed", cancelChange, "10:00:00")
		resumed   = entry("subhisgrp_3", "subscription_scheduled_change_removed", pauseChange, "10:00:00")
		renewed   = entry("subhisgrp_5", "subscription_renewed", "", "10:00:00")
	)
	for name, test := range map[string]struct {
		entries, scheduled, action, id string
	}{
		"a renewal":                    {renewed, "", "", ""},
		"nothing recorded long ago":    {"", "", "", ""},
		"another plan":                 {added, "", "Subscription Changed", "changed:subhisgrp_2"},
		"another plan while leaving":   {added, scheduled, "Subscription Changed", "changed:subhisgrp_2"},
		"to be canceled":               {canceling, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"canceled at the period's end": {logged, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"written both ways":            {logged + "," + canceling, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		// The history is listed newest first.
		"canceled after another plan":   {canceling + "," + earlier, scheduled, "Subscription Cancellation Scheduled", "cancellation:subhisgrp_4"},
		"another plan after canceling":  {added + "," + before, scheduled, "Subscription Changed", "changed:subhisgrp_2"},
		"a later update of one leaving": {renewed, scheduled, "", ""},
		"a plan change that follows": {
			entry("subhisgrp_6", "subscription_item_added", "", "10:00:03") + "," + renewed, "", "", "",
		},
		"an entry dated a little late": {
			entry("subhisgrp_6", "subscription_item_added", "", "10:00:01"), "", "Subscription Changed", "changed:subhisgrp_6",
		},
		"the cancellation withdrawn":  {withdrawn, "", "Subscription Changed", "changed:subhisgrp_1"},
		"a scheduled pause withdrawn": {resumed, "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				a := working()
				a.answers[historyPath] = `{"data":[` + test.entries + `]}`
				return a
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				items := resolve(t, executor, event("subscription.updated", subscription("active", test.scheduled))).GetOperations().GetItems()
				if !strings.HasSuffix(a.sent[0], "?occurred_at%5BGTE%5D=2026-12-01T09%3A59%3A00Z&occurred_at%5BLTE%5D=2026-12-01T10%3A00%3A05Z&per_page=50") {
					t.Errorf("sent %v", a.sent)
				}
				if test.action == "" {
					if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
						t.Errorf("items = %v", items)
					}
					return
				}
				if len(items) != 2 || items[1].GetTrack().GetAction() != test.action || items[1].GetMessageId() != test.id {
					t.Errorf("items = %v", items)
				}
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
			body := strings.Replace(event("subscription.updated", subscription("active", "")),
				"2026-12-01T10:00:00.123456Z", at.Format(time.RFC3339Nano), 1)
			each(t, func() *account {
				a := working()
				if test.before >= 0 {
					a.answers[historyPath] = fmt.Sprintf(`{"data":[{"group_id":"subhisgrp_5","occurred_at":%q,"detail":{"action":"subscription_payment_method_updated"}}]}`,
						at.Add(-test.before).Format(time.RFC3339Nano))
				}
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				if reply := resolve(t, executor, body); reply.GetIssue().GetKind() != test.issue {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func TestAnEventThatCannotBeResolved(t *testing.T) {
	created, updated := event("subscription.created", subscription("active", "")), event("subscription.updated", subscription("active", ""))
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
			each(t, func() *account {
				a := working()
				a.status = map[string]int{test.call: test.status}
				return a
			}, func(t *testing.T, executor integrations.Executor, _ *account) {
				if reply := resolve(t, executor, test.body); reply.GetIgnored() != test.ignored || reply.GetIssue().GetKind() != test.issue {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: paddle.SettingsVersion, Id: seller, Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})}, TopicId: "billing", Url: address,
		Active: active,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func destination(id string, active bool, url string) string {
	return fmt.Sprintf(`{"id":%q,"type":"url","destination":%q,"active":%v,"endpoint_secret_key":%q,"traffic_source":"platform","subscribed_events":[
		{"name":"subscription.created"},{"name":"subscription.updated"},{"name":"subscription.canceled"},
		{"name":"transaction.completed"},{"name":"transaction.payment_failed"}]}`, id, url, active, secret)
}

const (
	first  = "ntfset_01gkpjp8bkm3tm53kdgkx6sms7"
	second = "ntfset_01gkpjp8bkm3tm53kdgkx6sms8"
)

func TestTheDestinationIsKeptAtTheAddress(t *testing.T) {
	list := func(entries ...string) string {
		return `{"data":[` + strings.Join(entries, ",") + `],"meta":{"pagination":{"has_more":false}}}`
	}
	for name, test := range map[string]struct {
		listed string
		active bool
		sent   []string
	}{
		"made": {list(destination(second, true, "https://example.com/other")), true, []string{"POST /notification-settings"}},
		"kept, and a second one removed": {
			list(destination(first, true, address), destination(second, true, address)), true, []string{"DELETE /notification-settings/" + second},
		},
		"activated": {list(destination(first, false, address)), true, []string{"PATCH /notification-settings/" + first}},
		"simulations too": {list(strings.Replace(destination(second, true, address), "platform", "all", 1)), true,
			[]string{"POST /notification-settings", "DELETE /notification-settings/" + second}},
		"removed": {list(destination(first, true, address)), false, []string{"DELETE /notification-settings/" + first}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *account {
				return &account{answers: map[string]string{
					"GET /notification-settings":              test.listed,
					"POST /notification-settings":             `{"data":` + destination(first, true, address) + `}`,
					"PATCH /notification-settings/" + first:   `{}`,
					"DELETE /notification-settings/" + first:  ``,
					"DELETE /notification-settings/" + second: ``,
				}}
			}, func(t *testing.T, executor integrations.Executor, a *account) {
				reply := subscribe(t, executor, test.active)
				wantSecret := ""
				if test.active {
					wantSecret = secret
				}
				if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || reply.GetVerificationSettings()["signingSecret"] != wantSecret ||
					!slices.Equal(a.sent[1:], test.sent) {
					t.Errorf("reply = %v after %v", reply, a.sent)
				}
			})
		})
	}
}

// Another destination of the address may take the room that the kept one needs to be active.
func TestADestinationThatCannotBeActivatedIsTriedOnceMore(t *testing.T) {
	partial := strings.Replace(destination(second, true, address), `{"name":"transaction.completed"},`, "", 1)
	patch, remove := "PATCH /notification-settings/"+first, "DELETE /notification-settings/"+second
	each(t, func() *account {
		return &account{answers: map[string]string{
			"GET /notification-settings": `{"data":[` + destination(first, false, address) + "," + partial + `],"meta":{"pagination":{"has_more":false}}}`,
			remove:                       ``,
		}, status: map[string]int{patch: 400}}
	}, func(t *testing.T, executor integrations.Executor, a *account) {
		reply := subscribe(t, executor, true)
		if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || !slices.Equal(a.sent[1:], []string{patch, remove, patch}) {
			t.Errorf("reply = %v after %v", reply, a.sent)
		}
	})
}

func TestARefusedSubscription(t *testing.T) {
	for status, issue := range map[int]v1.IssueKind{
		400: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
	} {
		each(t, func() *account {
			a := working()
			a.status = map[string]int{"POST /notification-settings": status}
			return a
		}, func(t *testing.T, executor integrations.Executor, _ *account) {
			if reply := subscribe(t, executor, true); reply.GetIssue().GetKind() != issue || reply.GetVerificationSettings() != nil {
				t.Errorf("reply = %v", reply)
			}
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(paddle.New(&http.Client{Transport: working()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, paddle.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: paddle.ID, SettingsVersion: version, Access: integrations.ByCredentials(map[string]string{"apiKey": liveKey})},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || example.Account["apiKey"] == "" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsCustomersIsNotTheEnd(t *testing.T) {
	for body, complete := range map[string]bool{`{"data":[],"meta":{"pagination":{"has_more":false}}}`: true, `{"meta":{"pagination":{"has_more":false}}}`: false} {
		each(t, func() *account { return &account{answers: map[string]string{"GET /customers": body}} },
			func(t *testing.T, executor integrations.Executor, _ *account) {
				if page := read(t, executor, ""); page.GetComplete() != complete || (page.GetIssue() == nil) != complete {
					t.Errorf("%s: page = %v", body, page)
				}
			})
	}
}
