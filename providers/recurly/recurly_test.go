package recurly_test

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
	"github.com/getsphericon/integrations/providers/recurly"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// key is the one of the saved settings too.
	key    = "example"
	secret = "example-webhook-secret"
)

var credentials = map[string]string{"apiKey": key, "region": "eu"}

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
	user, password, sent := req.BasicAuth()
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "v3.eu.recurly.com" || !sent || user != key || password != "" ||
		req.Header.Get("Accept") != "application/vnd.recurly.v2021-02-25" {
		s.sent = append(s.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	s.sent = append(s.sent, req.URL.RequestURI())
	status, answer := http.StatusNotFound, `{"error":{"type":"not_found"}}`
	if known, ok := s.answers[req.URL.Path]; ok {
		status, answer = http.StatusOK, known
	}
	header := http.Header{}
	if set := s.status[req.URL.Path]; set != 0 {
		status, answer = set, `{"error":{}}`
		header.Set("Location", "https://example.com/elsewhere")
	}
	if set := s.refused[req.URL.Query().Get("cursor")]; set != 0 {
		status, answer = set, `{"error":{}}`
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func each(t *testing.T, open func() *site, run func(t *testing.T, executor integrations.Executor, s *site)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := open()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(recurly.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

const (
	uuid = "63ab531e1d5b1d47eaf1ef44eeb853c3"

	subscriptionPath = "/subscriptions/uuid-" + uuid
	invoicePath      = "/invoices/number-1000"
	transactionPath  = "/transactions/uuid-63abcf806e29cbfb3ec9c84e658777be"
	// failedInvoicePath is the invoice that the failed payment was to pay.
	failedInvoicePath = "/invoices/inv1"

	firstAccounts = "/accounts?limit=200&order=asc&sort=created_at"
)

var person = object{"code": "acct-1", "email": "ada@example.com", "first_name": "Ada", "last_name": "Lovelace"}

func subscription(state string, more object) string {
	document := object{
		"id": "sub1", "uuid": uuid, "state": state, "account": person, "plan": object{"id": "plan1", "code": "pro", "name": "Pro"},
		"currency": "EUR", "unit_amount": 29.5, "quantity": 2, "current_period_ends_at": "2027-01-01T10:00:00Z",
	}
	maps.Copy(document, more)
	return jsontest.Of(document)
}

// invoice is of the total. What was not paid of it was credited.
func invoice(state string, total, paid json.Number) string {
	return jsontest.Of(object{
		"id": "inv1", "number": "1000", "type": "charge", "state": state, "origin": "renewal", "account": person, "currency": "EUR",
		"total": total, "paid": paid, "balance": 0, "subscription_ids": list{"sub1"}, "customer_notes": "private words",
	})
}

// transaction is a payment of a part of its invoice.
func transaction(kind string) string {
	return jsontest.Of(object{
		"type": kind, "currency": "EUR", "amount": json.Number("25.05"), "invoice": object{"id": "inv1", "number": "1000"},
		"subscription_ids": list{"sub1"}, "status_message": "private words", "account": person,
	})
}

func working() *site {
	return &site{answers: map[string]string{
		"/sites":          `{"object":"list","data":[{"id":"e28zov4fw0v2","subdomain":"example"}]}`,
		"/accounts":       `{"object":"list","has_more":false,"data":[]}`,
		subscriptionPath:  subscription("active", nil),
		invoicePath:       invoice("paid", "29.05", "25.05"),
		failedInvoicePath: invoice("past_due", "29.05", "0.00"),
		transactionPath:   transaction("purchase"),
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
		Account: &v1.Account{ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return reply
}

func TestConnections(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	invalid := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	sites, both := []string{"/sites?limit=2"}, []string{"/sites?limit=2", "/accounts?limit=1"}
	for name, test := range map[string]struct {
		account map[string]string
		path    string
		status  int
		access  v1.CheckState
		issue   v1.IssueKind
		id      string
		sent    []string
	}{
		"connected":      {account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE, id: "e28zov4fw0v2", sent: both},
		"another region": {account: map[string]string{"apiKey": key, "region": "example.com"}, access: unavailable, issue: invalid},
		"no key":         {account: map[string]string{"region": "eu"}, access: unavailable, issue: invalid},
		"a refused key":  {account: credentials, path: "/sites", status: 401, access: unavailable, issue: invalid, sent: sites},
		"no accounts read": {
			account: credentials, path: "/accounts", status: 403, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, sent: both,
		},
		"throttled": {account: credentials, path: "/sites", status: 429, access: unknown, issue: v1.IssueKind_ISSUE_KIND_THROTTLED, sent: sites},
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

func importRequest(checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Id: "e28zov4fw0v2", Access: integrations.ByCredentials(credentials)}, StreamId: "customers",
		SyncMode: "all", Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint, window))
	require.NoError(t, err)
	return page
}

func TestAccountsArePagedWithinAPeriod(t *testing.T) {
	each(t, func() *site {
		return &site{answers: map[string]string{"/accounts": `{"has_more":true,"next":"/accounts?cursor=abc&limit=200","data":[
			{"id":"a1","email":"ada@example.com","first_name":"Ada","last_name":"Lovelace","company":"Engines","preferred_locale":"en-GB",
			"address":{"phone":"+44 20 7946 0958"}}]}`}}
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"}
		page := read(t, executor, "", window)
		assert.False(t, page.GetComplete())
		assert.Equal(t, "/accounts?cursor=abc&limit=200", string(page.GetCheckpoint()))
		require.Len(t, page.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(&v1.Customer{
			ExternalId: "a1", Email: "ada@example.com", Phone: "+442079460958", Locale: "en-GB", FirstName: "Ada", LastName: "Lovelace",
			Properties: map[string]*structpb.Value{"custom.company": structpb.NewStringValue("Engines")},
		}, page.GetOperations()[0].GetCustomer(), protocmp.Transform()))
		// The next page is read at Recurly's own address of it.
		read(t, executor, "/accounts?cursor=xyz", window)
		assert.Equal(t, []string{
			"/accounts?begin_time=2026-12-01T00%3A00%3A00Z&end_time=2026-12-02T00%3A00%3A00Z&limit=200&order=asc&sort=updated_at",
			"/accounts?cursor=xyz",
		}, s.sent)
	})
}

func TestTheKeyFollowsNoForeignCursor(t *testing.T) {
	each(t, func() *site {
		return &site{answers: map[string]string{"/accounts": `{"has_more":true,"next":"https://example.com/accounts?cursor=a","data":[]}`}}
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		_, err := executor.ReadImportPage(t.Context(), importRequest("", nil))
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{firstAccounts}, s.sent)
	})
}

func TestPagesEndRefuseAndStartOver(t *testing.T) {
	t.Run("the end", func(t *testing.T) {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			assert.Nil(t, page.GetIssue())
			assert.True(t, page.GetComplete())
		})
	})
	t.Run("refused", func(t *testing.T) {
		each(t, refusing("/accounts", 403), func(t *testing.T, executor integrations.Executor, _ *site) {
			page := read(t, executor, "", nil)
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, page.GetIssue().GetKind())
			assert.False(t, page.GetComplete())
		})
	})
	t.Run("a refused cursor", func(t *testing.T) {
		each(t, func() *site {
			s := working()
			s.refused = map[string]int{"gone": 400}
			return s
		}, func(t *testing.T, executor integrations.Executor, s *site) {
			assert.True(t, read(t, executor, "/accounts?cursor=gone", nil).GetComplete())
			assert.Equal(t, []string{"/accounts?cursor=gone", firstAccounts}, s.sent)
		})
	})
}

func digest(key string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "%d.%s", at.UnixMilli(), body)
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func header(key string, at time.Time, body string) string {
	return fmt.Sprintf("%d,%s", at.UnixMilli(), digest(key, at, body))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{{Name: "recurly-signature", Values: [][]byte{[]byte(signature)}}},
	})
	require.NoError(t, err)
	return reply
}

// event names its object in the field.
func event(objectType, eventType, field string, value any) string {
	return jsontest.Of(object{
		"id": "ra8foq26o2dt", "object_type": objectType, "site_id": "qc326l1hl8k9", "event_type": eventType, "event_time": "2026-12-01T10:00:00Z",
		field: value,
	})
}

func ofSubscription(eventType string) string { return event("subscription", eventType, "uuid", uuid) }

var (
	paid   = event("charge_invoice", "paid", "invoice_number", 1000)
	closed = event("invoice", "closed", "invoice_number", 1000)
	failed = event("payment", "failed", "uuid", "63abcf806e29cbfb3ec9c84e658777be")
)

const at = ":2026-12-01T10:00:00Z"

// reference is the one a delivery makes.
func reference(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	references := deliver(t, executor, header(secret, time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

func TestEventsOfOneSubscriptionAreToldApart(t *testing.T) {
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		id := func(body string) string { return reference(t, executor, body).GetDeliveryId() }
		upgrade := ofSubscription("updated")
		first := id(upgrade)
		assert.Equal(t, first, id(upgrade), "a retry")
		assert.NotEqual(t, first, id(jsontest.Edit(t, upgrade, jsontest.Replace("/event_time", "2026-12-01T11:00:00Z"))), "a later update")
		assert.NotEqual(t, first, id(ofSubscription("canceled")), "another event of the same time")
	})
}

// A key of one site is what tells the account apart.
func TestAKeyOfNotOneSite(t *testing.T) {
	for name, sites := range map[string]string{"none": `{"data":[]}`, "two": `{"data":[{"id":"a1"},{"id":"a2"}]}`} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.answers["/sites"] = sites
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := check(t, executor, credentials)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, reply.GetIssue().GetKind())
				assert.Empty(t, reply.GetAccountId())
			})
		})
	}
}

func TestWhichEventsAreReported(t *testing.T) {
	for name, test := range map[string]struct {
		body, kind, id string
	}{
		"created":            {ofSubscription("created"), "started", "started:" + uuid},
		"updated":            {ofSubscription("updated"), "changed", "changed:" + uuid + at},
		"reactivated":        {ofSubscription("reactivated"), "changed", "changed:" + uuid + at},
		"to be canceled":     {ofSubscription("canceled"), "cancellation", "cancellation:" + uuid + at},
		"expired":            {ofSubscription("expired"), "canceled", "canceled:" + uuid},
		"trial about to end": {ofSubscription("renewal.subscription_trial_expiring"), "trial_ending", "trial_ending:" + uuid + at},
		"invoice paid":       {paid, "paid", "paid:1000"},
		"invoice closed":     {closed, "paid", "paid:1000"},
		"payment failed":     {failed, "failed", "failed:63abcf806e29cbfb3ec9c84e658777be" + at},
		"renewed":            {ofSubscription("renewed"), "", ""},
		"paused":             {ofSubscription("paused"), "", ""},
		"another object":     {event("account", "created", "account_code", "a"), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, s *site) {
				if test.kind == "" {
					reply := deliver(t, executor, header(secret, time.Now(), test.body), test.body)
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, reply.GetOutcome())
					assert.Nil(t, reply.GetBusinessEvents())
					assert.Empty(t, s.sent)
					return
				}
				reported := reference(t, executor, test.body)
				assert.Equal(t, test.kind, reported.GetKind())
				assert.Equal(t, test.id, reported.GetDeliveryId())
				assert.Nil(t, reported.GetPerson())
				assert.True(t, integrations.ValidNotificationReference(reported))
				assert.Empty(t, s.sent)
			})
		})
	}
}

func TestSignatures(t *testing.T) {
	body := ofSubscription("created")
	now := time.Now()
	verified, forged := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signature string
		want      v1.CallbackOutcome
	}{
		"signed":         {header(secret, now, body), verified},
		"while rolled":   {header("old", now, body) + "," + digest(secret, now, body), verified},
		"another secret": {header("other", now, body), forged},
		"another body":   {header(secret, now, body+" "), forged},
		"replayed later": {header(secret, now.Add(-6*time.Minute), body), forged},
		"unsigned":       {"", forged},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				assert.Equal(t, test.want, deliver(t, executor, test.signature, body).GetOutcome())
			})
		})
	}
}

// The body is signed with the empty key, which is what a secret that is not there would check it with.
func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	body := ofSubscription("created")
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: &v1.Account{ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
			Body:    []byte(body),
			Headers: []*v1.CallbackHeader{{Name: "recurly-signature", Values: [][]byte{[]byte(header("", time.Now(), body))}}},
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
		assert.Nil(t, reply.GetBusinessEvents())
	})
}

func TestAnUnreadableWebhookIsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":             `<xml/>`,
		"an id that is a path": event("subscription", "created", "uuid", "../x"),
		"no invoice number":    event("invoice", "closed", "invoice_number", nil),
		"no time":              jsontest.Edit(t, ofSubscription("created"), jsontest.Replace("/event_time", "soon")),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := deliver(t, executor, header(secret, time.Now(), body), body)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, reply.GetOutcome())
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Id: "e28zov4fw0v2", Access: integrations.ByCredentials(credentials)},
		Reference: reference(t, executor, body),
	})
	require.NoError(t, err)
	return reply
}

func TestAnEventIsAboutItsAccount(t *testing.T) {
	// ofPlan are the properties of a subscription, and more of them.
	ofPlan := func(more object) object {
		properties := object{
			"currency": "EUR", "currentPeriodEndsAt": "2027-01-01T10:00:00Z", "plan": "Pro", "priceId": "pro", "productId": "plan1", "quantity": 2,
			"subscriptionId": "sub1", "unitAmount": 29.5,
		}
		maps.Copy(properties, more)
		return properties
	}
	for name, test := range map[string]struct {
		body, path, answer, action string
		properties                 object
	}{
		"started on trial": {
			ofSubscription("created"), subscriptionPath, subscription("active", object{"trial_ends_at": "2026-12-08T10:00:00Z"}), "Subscription Started",
			ofPlan(object{"status": "trialing", "trialEndsAt": "2026-12-08T10:00:00Z"}),
		},
		"to be canceled": {
			ofSubscription("canceled"), subscriptionPath, subscription("canceled", object{"expires_at": "2027-02-01T10:00:00Z"}), "Subscription Cancellation Scheduled",
			ofPlan(object{"status": "active", "cancelsAt": "2027-02-01T10:00:00Z"}),
		},
		"over": {
			ofSubscription("expired"), subscriptionPath, subscription("expired", object{"expiration_reason": "nonpayment"}), "Subscription Canceled",
			ofPlan(object{"status": "canceled", "cancellationReason": "nonpayment"}),
		},
		"paid": {
			paid, invoicePath, invoice("paid", "29.05", "25.05"), "Invoice Paid",
			object{
				"amountPaid": json.Number("25.05"), "billingReason": "subscription_cycle", "currency": "EUR", "invoiceId": "inv1", "invoiceNumber": "1000",
				"subscriptionId": "sub1", "total": json.Number("29.05"),
			},
		},
		"failed": {
			failed, transactionPath, transaction("purchase"), "Payment Failed",
			object{
				"amountDue": json.Number("25.05"), "billingReason": "subscription_cycle", "currency": "EUR", "invoiceId": "inv1", "invoiceNumber": "1000",
				"subscriptionId": "sub1", "total": json.Number("29.05"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.answers[test.path] = test.answer
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","name":"Ada Lovelace"}`)
				assert.Empty(t, items[0].GetUserId())
				track := items[1]
				assert.Equal(t, test.action, track.GetTrack().GetAction())
				jsontest.Same(t, track.GetTrack().GetPropertiesJson(), jsontest.Of(test.properties))
				assert.NotNil(t, track.GetPropertiesAsOf())
				assert.Equal(t, int64(1796119200), track.GetOccurredAt().GetSeconds())
			})
		})
	}
}

func TestAnEventThatReportsNothing(t *testing.T) {
	for name, test := range map[string]struct {
		body, path, answer, reason string
	}{
		"not started yet": {ofSubscription("created"), subscriptionPath, subscription("future", nil), "the subscription has not started"},
		"an update of one that ended": {
			ofSubscription("updated"), subscriptionPath, subscription("expired", nil), "the subscription is over",
		},
		"no trial": {
			ofSubscription("renewal.subscription_trial_expiring"), subscriptionPath, subscription("active", nil), "no trial is about to end",
		},
		"an invoice that failed": {closed, invoicePath, invoice("failed", "29", "0"), "the invoice was not paid"},
		"an invoice of nothing":  {closed, invoicePath, invoice("paid", "0.0", "0.0"), "the invoice was not paid"},
		"a verification":         {failed, transactionPath, transaction("verify"), "the payment was for no invoice"},
		"no email": {
			ofSubscription("created"), subscriptionPath, subscription("active", object{"account": object{"code": "a"}}), "the account has no email address",
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.answers[test.path] = test.answer
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				require.Len(t, items, 1)
				assert.Equal(t, test.reason, items[0].GetIgnore().GetReason())
			})
		})
	}
}

func TestAnEventThatCannotBeResolved(t *testing.T) {
	created := ofSubscription("created")
	for name, test := range map[string]struct {
		body, path string
		status     int
		ignored    v1.NotificationIgnoreReason
		issue      v1.IssueKind
	}{
		"gone":            {created, subscriptionPath, 404, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, 0},
		"a lost read":     {closed, invoicePath, 403, 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled later": {failed, failedInvoicePath, 429, 0, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, refusing(test.path, test.status), func(t *testing.T, executor integrations.Executor, _ *site) {
				reply := resolve(t, executor, test.body)
				assert.Equal(t, test.ignored, reply.GetIgnored())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Nil(t, reply.GetOperations())
			})
		})
	}
}

func TestAFailedPaymentOfAnInvoiceThatIsGone(t *testing.T) {
	each(t, refusing(failedInvoicePath, 404), func(t *testing.T, executor integrations.Executor, s *site) {
		items := resolve(t, executor, failed).GetOperations().GetItems()
		assert.Equal(t, []string{transactionPath, failedInvoicePath}, s.sent)
		require.Len(t, items, 2)
		assert.Equal(t, "Payment Failed", items[1].GetTrack().GetAction())
		jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(),
			`{"amountDue":25.05,"currency":"EUR","invoiceId":"inv1","invoiceNumber":"1000","subscriptionId":"sub1"}`)
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(recurly.New(&http.Client{Transport: working()})))
	integrationstest.SettingsVersions(t, registry, recurly.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: recurly.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
		})
}

func TestAPageWithoutItsAccountsIsNotTheEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"empty":   {`{"has_more":false,"data":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"missing": {`{"has_more":false}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site { return &site{answers: map[string]string{"/accounts": test.body}} },
				func(t *testing.T, executor integrations.Executor, _ *site) {
					page := read(t, executor, "", nil)
					assert.Equal(t, test.want, page.GetIssue().GetKind())
					assert.Equal(t, test.want == v1.IssueKind_ISSUE_KIND_UNSPECIFIED, page.GetComplete())
				})
		})
	}
}
