package recurly_test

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
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/recurly"
)

const (
	key    = "example-private-key"
	secret = "example-webhook-secret"
)

var credentials = map[string]string{"apiKey": key, "region": "eu"}

// site answers GET requests by path and keeps those it was sent.
type site struct {
	answers map[string]string
	status  map[string]int
	refused map[string]int
	sent    []string
}

func (s *site) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, sent := req.BasicAuth()
	if req.Method != http.MethodGet || req.URL.Host != "v3.eu.recurly.com" || !sent || user != key || password != "" ||
		req.Header.Get("Accept") != "application/vnd.recurly.v2021-02-25" {
		return nil, fmt.Errorf("unexpected request")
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
			registry := integrations.NewRegistry()
			if err := registry.Register(recurly.New(&http.Client{Transport: s})); err != nil {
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

const (
	subscriptionPath = "/subscriptions/uuid-63ab531e1d5b1d47eaf1ef44eeb853c3"
	invoicePath      = "/invoices/number-1000"
	transactionPath  = "/transactions/uuid-63abcf806e29cbfb3ec9c84e658777be"
)

const person = `"account":{"code":"acct-1","email":"ada@example.com","first_name":"Ada","last_name":"Lovelace"}`

func subscription(state, more string) string {
	return fmt.Sprintf(`{"id":"sub1","uuid":"63ab531e1d5b1d47eaf1ef44eeb853c3","state":%q,%s,"plan":{"id":"plan1","code":"pro","name":"Pro"},
		"currency":"EUR","unit_amount":29.5,"quantity":2,"current_period_ends_at":"2027-01-01T10:00:00Z"%s}`, state, person, more)
}

func invoice(state, total string) string {
	return fmt.Sprintf(`{"id":"inv1","number":"1000","type":"charge","state":%q,"origin":"renewal",%s,"currency":"EUR",
		"total":%s,"paid":%s,"balance":0,"subscription_ids":["sub1"],"customer_notes":"private words"}`, state, person, total, total)
}

func working() *site {
	return &site{answers: map[string]string{
		"/sites":         `{"object":"list","data":[{"id":"e28zov4fw0v2","subdomain":"example"}]}`,
		"/accounts":      `{"object":"list","has_more":false,"data":[]}`,
		subscriptionPath: subscription("active", ""),
		invoicePath:      invoice("paid", "29.05"),
		"/invoices/inv1": invoice("past_due", "29.05"),
		transactionPath: `{"type":"purchase","currency":"EUR","amount":29.05,"invoice":{"id":"inv1","number":"1000"},
			"subscription_ids":["sub1"],"status_message":"private words",` + person + `}`,
	}}
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Credentials: account,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestConnections(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	invalid := v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS
	for name, test := range map[string]struct {
		account map[string]string
		path    string
		status  int
		access  v1.CheckState
		issue   v1.CheckIssue
	}{
		"connected":           {account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE},
		"another region":      {account: map[string]string{"apiKey": key, "region": "example.com"}, access: unavailable, issue: invalid},
		"no key":              {account: map[string]string{"region": "eu"}, access: unavailable, issue: invalid},
		"a refused key":       {account: credentials, path: "/sites", status: 401, access: unavailable, issue: invalid},
		"no accounts read":    {account: credentials, path: "/accounts", status: 403, access: unavailable, issue: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		"no such route":       {account: credentials, path: "/sites", status: 404, access: unknown, issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"throttled":           {account: credentials, path: "/sites", status: 429, access: unknown, issue: v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"Recurly is down":     {account: credentials, path: "/sites", status: 503, access: unknown, issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"a redirect is ended": {account: credentials, path: "/sites", status: 302, access: unknown, issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.status = map[string]int{test.path: test.status}
				return s
			}, func(t *testing.T, executor integrations.Executor, s *site) {
				reply := check(t, executor, test.account)
				wantID := ""
				if test.issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
					wantID = "e28zov4fw0v2"
				}
				if reply.GetAccess() != test.access || reply.GetIssue() != test.issue || reply.GetAccountId() != wantID {
					t.Errorf("check = %v", reply)
				}
				if test.status == 302 && len(s.sent) != 1 {
					t.Errorf("sent %v", s.sent)
				}
			})
		})
	}
}

func TestAnAnswerThatIsNotJSON(t *testing.T) {
	each(t, func() *site {
		return &site{answers: map[string]string{"/sites": `<html>`}}
	}, func(t *testing.T, executor integrations.Executor, _ *site) {
		_, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Credentials: credentials,
		})
		if err == nil || strings.Contains(err.Error(), key) {
			t.Errorf("err = %v", err)
		}
	})
}

func read(t *testing.T, executor integrations.Executor, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, AccountId: "e28zov4fw0v2", StreamId: "customers",
		SyncMode: "all", Credentials: credentials, Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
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
		if page.GetComplete() || string(page.GetCheckpoint()) != "/accounts?cursor=abc&limit=200" || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		customer := page.GetOperations()[0].GetCustomer()
		if customer.GetExternalId() != "a1" || customer.GetPhone() != "+442079460958" || customer.GetLocale() != "en-GB" ||
			customer.GetEmailSubscription() != nil || customer.GetProperties()["custom.company"].GetStringValue() != "Engines" {
			t.Errorf("customer = %v", customer)
		}
		// The next page is read at Recurly's own address of it.
		read(t, executor, "/accounts?cursor=xyz", window)
		want := []string{
			"/accounts?begin_time=2026-12-01T00%3A00%3A00Z&end_time=2026-12-02T00%3A00%3A00Z&limit=200&order=asc&sort=updated_at",
			"/accounts?cursor=xyz",
		}
		if !slices.Equal(s.sent, want) {
			t.Errorf("sent %v", s.sent)
		}
	})
}

func TestTheKeyFollowsNoForeignCursor(t *testing.T) {
	each(t, func() *site {
		return &site{answers: map[string]string{"/accounts": `{"has_more":true,"next":"https://example.com/accounts?cursor=a","data":[]}`}}
	}, func(t *testing.T, executor integrations.Executor, _ *site) {
		_, err := executor.(integrations.ImportStreamReader).ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, AccountId: "e", StreamId: "customers", SyncMode: "all",
			Credentials: credentials,
		})
		if err == nil {
			t.Error("a foreign next page was accepted")
		}
	})
}

func TestPagesEndRefuseAndStartOver(t *testing.T) {
	for status, issue := range map[int]v1.CheckIssue{
		200: v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, 401: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS,
		403: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, 429: v1.CheckIssue_CHECK_ISSUE_THROTTLED,
		500: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE,
	} {
		each(t, func() *site {
			s := working()
			if status != 200 {
				s.status = map[string]int{"/accounts": status}
			}
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *site) {
			if page := read(t, executor, "", nil); page.GetIssue() != issue || page.GetComplete() != (status == 200) {
				t.Errorf("page = %v", page)
			}
		})
	}
	each(t, func() *site {
		s := working()
		s.refused = map[string]int{"gone": 400}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *site) {
		if page := read(t, executor, "/accounts?cursor=gone", nil); !page.GetComplete() || len(s.sent) != 2 {
			t.Errorf("page = %v after %v", page, s.sent)
		}
	})
}

func header(key string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "%d.%s", at.UnixMilli(), body)
	return fmt.Sprintf("%d,%x", at.UnixMilli(), mac.Sum(nil))
}

func deliver(t *testing.T, executor integrations.Executor, signature, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"signingSecret": secret},
		Headers: []*v1.CallbackHeader{{Name: "recurly-signature", Values: [][]byte{[]byte(signature)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

const uuid = "63ab531e1d5b1d47eaf1ef44eeb853c3"

func event(object, eventType, more string) string {
	return fmt.Sprintf(`{"id":"ra8foq26o2dt","object_type":%q,"site_id":"qc326l1hl8k9","event_type":%q,"event_time":"2026-12-01T10:00:00Z",%s}`,
		object, eventType, more)
}

func ofSubscription(eventType string) string {
	return event("subscription", eventType, `"uuid":"`+uuid+`"`)
}

var (
	paid   = event("charge_invoice", "paid", `"invoice_number":1000`)
	closed = event("invoice", "closed", `"invoice_number":1000`)
	failed = event("payment", "failed", `"uuid":"63abcf806e29cbfb3ec9c84e658777be"`)
)

const at = ":2026-12-01T10:00:00Z"

func TestEventsOfOneSubscriptionAreToldApart(t *testing.T) {
	each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
		id := func(body string) string {
			return deliver(t, executor, header(secret, time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()[0].GetDeliveryId()
		}
		upgrade := ofSubscription("updated")
		later := strings.Replace(upgrade, "10:00:00Z", "11:00:00Z", 1)
		first, retried := id(upgrade), id(upgrade)
		if first != retried || id(upgrade) == id(later) || id(upgrade) == id(ofSubscription("canceled")) {
			t.Errorf("ids = %q, %q, %q", id(upgrade), id(later), id(ofSubscription("canceled")))
		}
	})
}

// A key of one site is what tells the account apart.
func TestAKeyOfNotOneSite(t *testing.T) {
	for _, sites := range []string{`{"data":[]}`, `{"data":[{"id":"a1"},{"id":"a2"}]}`} {
		each(t, func() *site {
			s := working()
			s.answers["/sites"] = sites
			return s
		}, func(t *testing.T, executor integrations.Executor, _ *site) {
			reply := check(t, executor, credentials)
			if reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED || reply.GetAccountId() != "" {
				t.Errorf("check = %v", reply)
			}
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
		"another object":     {event("account", "created", `"account_code":"a"`), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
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
	body := ofSubscription("created")
	now := time.Now()
	verified, forged := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		signature string
		want      v1.CallbackOutcome
	}{
		"signed":         {header(secret, now, body), verified},
		"while rolled":   {header("old", now, body) + "," + strings.Split(header(secret, now, body), ",")[1], verified},
		"another secret": {header("other", now, body), forged},
		"another body":   {header(secret, now, body+" "), forged},
		"replayed later": {header(secret, now.Add(-6*time.Minute), body), forged},
		"unsigned":       {"", forged},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
				if reply := deliver(t, executor, test.signature, body); reply.GetOutcome() != test.want {
					t.Errorf("outcome = %v", reply.GetOutcome())
				}
			})
		})
	}
}

func TestAnUnreadableWebhookIsMalformed(t *testing.T) {
	for _, body := range []string{
		`<xml/>`, event("subscription", "created", `"uuid":"../x"`), event("invoice", "closed", `"invoice_number":null,"x":1`),
		strings.Replace(ofSubscription("created"), "2026-12-01T10:00:00Z", "soon", 1),
	} {
		each(t, working, func(t *testing.T, executor integrations.Executor, _ *site) {
			reply := deliver(t, executor, header(secret, time.Now(), body), body)
			if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED {
				t.Errorf("outcome = %v for %s", reply.GetOutcome(), body)
			}
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, header(secret, time.Now(), body), body).GetBusinessEvents().GetNotificationReferences()[0]
	reply, err := executor.(integrations.NotificationResolver).ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		ProviderId: recurly.ID, SettingsVersion: recurly.SettingsVersion, AccountId: "e28zov4fw0v2", Credentials: credentials,
		Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestAnEventIsAboutItsAccount(t *testing.T) {
	for name, test := range map[string]struct {
		body, state, more, action, properties string
	}{
		"started on trial": {
			ofSubscription("created"), "active", `,"trial_ends_at":"2026-12-08T10:00:00Z"`, "Subscription Started",
			`{"currency":"EUR","currentPeriodEndsAt":"2027-01-01T10:00:00Z","plan":"Pro","priceId":"pro","productId":"plan1","quantity":2,` +
				`"status":"trialing","subscriptionId":"sub1","trialEndsAt":"2026-12-08T10:00:00Z","unitAmount":29.5}`,
		},
		"to be canceled": {
			ofSubscription("canceled"), "canceled", `,"expires_at":"2027-01-01T10:00:00Z"`, "Subscription Cancellation Scheduled",
			`{"cancelsAt":"2027-01-01T10:00:00Z","currency":"EUR","currentPeriodEndsAt":"2027-01-01T10:00:00Z","plan":"Pro","priceId":"pro",` +
				`"productId":"plan1","quantity":2,"status":"active","subscriptionId":"sub1","unitAmount":29.5}`,
		},
		"over": {
			ofSubscription("expired"), "expired", `,"expiration_reason":"nonpayment"`, "Subscription Canceled",
			`{"cancellationReason":"nonpayment","currency":"EUR","currentPeriodEndsAt":"2027-01-01T10:00:00Z","plan":"Pro","priceId":"pro",` +
				`"productId":"plan1","quantity":2,"status":"canceled","subscriptionId":"sub1","unitAmount":29.5}`,
		},
		"paid": {
			paid, "active", "", "Invoice Paid",
			`{"amountPaid":29.05,"billingReason":"subscription_cycle","currency":"EUR","invoiceId":"inv1","invoiceNumber":"1000",` +
				`"subscriptionId":"sub1","total":29.05}`,
		},
		"failed": {
			failed, "active", "", "Payment Failed",
			`{"amountDue":29.05,"billingReason":"subscription_cycle","currency":"EUR","invoiceId":"inv1","invoiceNumber":"1000",` +
				`"subscriptionId":"sub1","total":29.05}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.answers[subscriptionPath] = subscription(test.state, test.more)
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				track := items[1]
				if string(items[0].GetIdentify().GetTraitsJson()) != `{"email":"ada@example.com","name":"Ada Lovelace"}` ||
					items[0].GetUserId() != "" || track.GetTrack().GetAction() != test.action ||
					string(track.GetTrack().GetPropertiesJson()) != test.properties || track.GetPropertiesAsOf() == nil ||
					track.GetOccurredAt().GetSeconds() != 1796119200 {
					t.Errorf("items = %v\n%s", items, track.GetTrack().GetPropertiesJson())
				}
			})
		})
	}
}

func TestAnEventThatReportsNothing(t *testing.T) {
	for name, test := range map[string]struct {
		body, path, answer string
	}{
		"not started yet":             {ofSubscription("created"), subscriptionPath, subscription("future", "")},
		"an update of one that ended": {ofSubscription("updated"), subscriptionPath, subscription("expired", "")},
		"no trial":                    {ofSubscription("renewal.subscription_trial_expiring"), subscriptionPath, subscription("active", "")},
		"an invoice that failed":      {closed, invoicePath, invoice("failed", "29")},
		"an invoice of nothing":       {closed, invoicePath, invoice("paid", "0.0")},
		"a verification":              {failed, transactionPath, `{"type":"verify","amount":1,` + person + `}`},
		"no email":                    {ofSubscription("created"), subscriptionPath, `{"id":"sub1","state":"active","account":{"code":"a"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.answers[test.path] = test.answer
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				items := resolve(t, executor, test.body).GetOperations().GetItems()
				if len(items) != 1 || items[0].GetIgnore().GetReason() == "" {
					t.Errorf("items = %v", items)
				}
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
		issue      v1.CheckIssue
	}{
		"gone":            {created, subscriptionPath, 404, v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND, 0},
		"a refused key":   {created, subscriptionPath, 401, 0, v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS},
		"a lost read":     {closed, invoicePath, 403, 0, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED},
		"throttled":       {failed, transactionPath, 429, 0, v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"throttled later": {failed, "/invoices/inv1", 429, 0, v1.CheckIssue_CHECK_ISSUE_THROTTLED},
		"down":            {created, subscriptionPath, 500, 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
		"a redirect":      {created, subscriptionPath, 302, 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *site {
				s := working()
				s.status = map[string]int{test.path: test.status}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *site) {
				if reply := resolve(t, executor, test.body); reply.GetIgnored() != test.ignored || reply.GetIssue() != test.issue {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(recurly.New(&http.Client{Transport: working()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, recurly.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.(integrations.ConnectionChecker).CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: recurly.ID, SettingsVersion: version,
				Credentials: map[string]string{"apiKey": key, "region": example.Account["region"]},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
