package cloudpayments_test

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/cloudpayments"
)

const (
	public  = "pk_example"
	secret  = "example-api-secret"
	address = "https://app.example.com/hooks/abc"
)

var credentials = map[string]string{"publicId": public, "apiSecret": secret}

// service answers by path, or by path and page, and keeps what it was sent.
type service struct {
	answers map[string]string
	status  map[string]int
	sent    []string
	updates map[string]string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	user, password, sent := req.BasicAuth()
	if req.Method != http.MethodPost || req.URL.Host != "api.cloudpayments.ru" || !sent || user != public || password != secret {
		return nil, fmt.Errorf("unexpected request")
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	var input struct {
		PageNumber, TransactionId      int
		CreatedDateGte, CreatedDateLte string
	}
	_ = json.Unmarshal(body, &input)
	if req.URL.Path == "/v2/payments/list" && (input.PageNumber < 1 ||
		input.CreatedDateGte != "2010-01-01T00:00:00Z" || input.CreatedDateLte != "2026-06-01T00:00:00Z") {
		return nil, fmt.Errorf("unexpected listing %s", body)
	}
	key := req.URL.Path
	switch {
	case input.PageNumber > 0:
		key += fmt.Sprintf("#%d", input.PageNumber)
	case input.TransactionId > 0:
		key += fmt.Sprintf("#%d", input.TransactionId)
	}
	s.sent = append(s.sent, key)
	if strings.HasSuffix(req.URL.Path, "/update") {
		s.updates[strings.Split(req.URL.Path, "/")[3]] = string(body)
	}
	status, answer := http.StatusOK, `{"Success":true,"Message":null}`
	if strings.HasSuffix(req.URL.Path, "/get") && strings.HasPrefix(req.URL.Path, "/site/") {
		answer = `{"Success":true,"Model":{"IsEnabled":false,"Address":null,"HttpMethod":"GET","Encoding":"UTF8","Format":"CloudPayments"}}`
	}
	if known, ok := s.answers[key]; ok {
		answer = known
	}
	header := http.Header{}
	if set := s.status[key]; set != 0 {
		status = set
		header.Set("Location", "https://example.com/elsewhere")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func each(t *testing.T, open func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := &service{}
			if open != nil {
				s = open()
			}
			s.updates = map[string]string{}
			registry := executor.NewRegistry()
			if err := registry.Register(cloudpayments.New(&http.Client{Transport: s})); err != nil {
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

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestConnections(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		account map[string]string
		status  int
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"connected":     {account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE},
		"no secret":     {account: map[string]string{"publicId": public}, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a refused key": {account: credentials, status: 401, access: unavailable, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":     {account: credentials, status: 429, access: unknown, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{status: map[string]int{"/test": test.status}} },
				func(t *testing.T, executor integrations.Executor, s *service) {
					reply := check(t, executor, test.account)
					wantID := ""
					if test.issue == v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
						wantID = public
					}
					if reply.GetAccess() != test.access || reply.GetIssue().GetKind() != test.issue || reply.GetAccountId() != wantID {
						t.Errorf("check = %v", reply)
					}
				})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(cloudpayments.New(&http.Client{Transport: &service{}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, cloudpayments.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: version, Access: integrations.ByCredentials(map[string]string{"publicId": public, "apiSecret": secret})},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || example.Account["publicId"] == "" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func sign(body, key string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func callback(t *testing.T, executor integrations.Executor, body, signature string) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion}, Method: http.MethodPost, Url: address,
		Body: []byte(body), Settings: map[string]string{"apiSecret": secret},
		Headers: []*v1.CallbackHeader{
			{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}},
			{Name: "Content-HMAC", Values: [][]byte{[]byte(signature)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func form(pairs ...string) string {
	values := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values.Encode()
}

// payment is a Pay with the fields given over its own.
func payment(pairs ...string) string {
	values, _ := url.ParseQuery(form("TransactionId", "1001", "Amount", "100.50", "Currency", "RUB", "DateTime", "2026-05-01 10:00:00",
		"TestMode", "0", "Status", "Completed", "OperationType", "Payment", "GatewayName", "Example", "Email", "ada@example.com", "AccountId", "user-1"))
	for i := 0; i < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
		if pairs[i+1] == "" {
			values.Del(pairs[i])
		}
	}
	return values.Encode()
}

func subscriptionForm(status, successful string) string {
	return form("Id", "sc_1", "AccountId", "user-1", "Email", "ada@example.com", "Amount", "399.00", "Currency", "RUB",
		"Interval", "Month", "Period", "2", "Status", status, "SuccessfulTransactionsNumber", successful,
		"FailedTransactionsNumber", "1", "NextTransactionDate", "2026-06-01 10:00:00")
}

// acknowledged checks the answer CloudPayments takes a notification by.
func acknowledged(t *testing.T, reply *v1.VerifyCallbackResponse) *v1.BusinessEvents {
	t.Helper()
	ack := reply.GetAcknowledgement()
	if reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || ack.GetStatusCode() != 200 ||
		ack.GetContentType() != "application/json" || string(ack.GetBody()) != `{"code":0}` {
		t.Fatalf("reply = %v", reply)
	}
	return reply.GetBusinessEvents()
}

func TestOrders(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *service) {
		for _, body := range []string{payment()} {
			events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
			order := events.GetOperations()[0].GetOrder()
			if events.GetDeliveryId() != "paid:1001" || order.GetExternalId() != "1001" || order.GetTotal() != "100.50" ||
				order.GetCurrency() != "RUB" || order.GetEmail() != "ada@example.com" ||
				order.GetOccurredAt() != "2026-05-01T10:00:00Z" || order.GetUpdatedAt() != "2026-05-01T10:00:00Z" {
				t.Errorf("events = %v", events)
			}
		}
		for name, body := range map[string]string{
			"an authorization":  payment("Status", "Authorized"),
			"a test":            payment("TestMode", "1"),
			"no test mode":      payment("TestMode", ""),
			"a payout":          payment("OperationType", "CardPayout"),
			"a check":           payment("GatewayName", ""),
			"no email":          payment("Email", ""),
			"a test decline":    form("TransactionId", "1", "ReasonCode", "5051", "TestMode", "1", "Email", "ada@example.com"),
			"a cancel":          form("TransactionId", "1001", "Amount", "100.50", "DateTime", "2026-05-01 10:00:00"),
			"a renewal":         subscriptionForm("Active", "3"),
			"a payout refunded": form("TransactionId", "5", "PaymentTransactionId", "4", "OperationType", "CardPayout"),
			"a declined refund": refundForm("Status", "Declined"),
			"a pending refund":  refundForm("Status", "Authorized"),
			"a past due one":    subscriptionForm("PastDue", "3"),
		} {
			events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
			if len(events.GetOperations()) != 1 || events.GetOperations()[0].GetIgnore().GetReason() == "" || events.GetDeliveryId() == "" {
				t.Errorf("%s: events = %v", name, events)
			}
		}
	})
}

func TestRefusedCallbacks(t *testing.T) {
	unauthentic, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *service) {
		for name, test := range map[string]struct {
			body, signature string
			want            v1.CallbackOutcome
		}{
			"another secret":     {payment(), sign(payment(), "other"), unauthentic},
			"a changed body":     {payment("Amount", "1.00"), sign(payment(), secret), unauthentic},
			"no signature":       {payment(), "", unauthentic},
			"not a form":         {"%zz", sign("%zz", secret), malformed},
			"no transaction":     {"Amount=1", sign("Amount=1", secret), malformed},
			"a bad amount":       {payment("Amount", "1e3"), sign(payment("Amount", "1e3"), secret), malformed},
			"a bad refund":       {form("TransactionId", "5", "PaymentTransactionId", "x"), sign(form("TransactionId", "5", "PaymentTransactionId", "x"), secret), malformed},
			"a bad subscription": {subscriptionForm("Active", "?"), sign(subscriptionForm("Active", "?"), secret), malformed},
		} {
			if got := callback(t, executor, test.body, test.signature); got.GetOutcome() != test.want || got.GetResult() != nil {
				t.Errorf("%s = %v", name, got)
			}
		}
	})
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
		Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestEvents(t *testing.T) {
	declined := form("TransactionId", "1002", "Amount", "50.00", "Currency", "RUB", "DateTime", "2026-05-02 10:00:00", "TestMode", "0",
		"ReasonCode", "5051", "Reason", "InsufficientFunds", "OperationType", "Payment", "Email", "ada@example.com",
		"InvoiceId", "A-1", "SubscriptionId", "sc_1")
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *service) {
		for body, want := range map[string]struct{ id, action, properties string }{
			declined: {"failed:1002", "Payment Failed", `{"amountDue":50.00,"currency":"RUB","invoiceId":"1002","invoiceNumber":"A-1","subscriptionId":"sc_1","total":50.00}`},
			subscriptionForm("Active", "1"): {"started:sc_1", "Subscription Started",
				`{"currency":"RUB","currentPeriodEndsAt":"2026-06-01T10:00:00Z","interval":"month","intervalCount":2,"status":"active","subscriptionId":"sc_1","unitAmount":399.00}`},
			subscriptionForm("Rejected", "3"): {"canceled:sc_1", "Subscription Canceled",
				`{"cancellationReason":"Rejected","currency":"RUB","interval":"month","intervalCount":2,"status":"canceled","subscriptionId":"sc_1","unitAmount":399.00}`},
		} {
			events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
			reference := events.GetNotificationReferences()[0]
			if reference.GetPerson().GetEmail() != "ada@example.com" || reference.GetDeliveryId() != want.id {
				t.Fatalf("reference = %v", reference)
			}
			items := resolve(t, executor, reference).GetOperations().GetItems()
			if len(items) != 2 || items[0].GetMessageId() != want.id || items[1].GetTrack().GetAction() != want.action ||
				string(items[1].GetTrack().GetPropertiesJson()) != want.properties {
				t.Errorf("%s: %v %s", want.id, items, items[len(items)-1].GetTrack().GetPropertiesJson())
			}
		}
	})
}

// operation is one as /payments/get and /v2/payments/list tell it.
func operation(id, kind int, amount, more string) string {
	return fmt.Sprintf(`{"PublicId":"pk_example","TransactionId":%d,"Type":%d,"Amount":%s,"Currency":"RUB","Email":"ada@example.com",
		"Status":"Completed","TestMode":false,"OriginalTransactionId":null,"CreatedDateIso":"2026-05-01T10:00:00",
		"AuthDateIso":"2026-05-01T10:00:02","ConfirmDateIso":"2026-05-01T10:00:05"%s}`, id, kind, amount, more)
}

func model(value string) string { return `{"Success":true,"Model":` + value + `}` }

func refundForm(pairs ...string) string {
	return form(append([]string{"TransactionId", "2001", "PaymentTransactionId", "1001", "Amount", "30.00", "DateTime", "2026-05-03 09:00:00",
		"OperationType", "Refund", "Email", "ada@example.com"}, pairs...)...)
}

// refundOperation is the refund of payment 1001 as /payments/get tells it. The reference names no Type
// for a refund.
func refundOperation(more string) string {
	return model(`{"PublicId":"pk_example","TransactionId":2001,"Amount":25.5,"Currency":"RUB","Status":"Completed","TestMode":false,
		"OriginalTransactionId":1001,"CreatedDateIso":"2026-05-03T09:00:00","ConfirmDateIso":"2026-05-04T08:00:00"` + more + `}`)
}

func TestRefunds(t *testing.T) {
	body := refundForm()
	paid := model(operation(1001, 0, "100.5", ""))
	for name, test := range map[string]struct {
		refund, payment string
		status          int
		issue           v1.IssueKind
		want            string
	}{
		"recorded":          {want: "order"},
		"declined":          {refund: refundOperation(`,"Status":"Declined"`), want: "ignore"},
		"pending":           {refund: refundOperation(`,"Status":"Authorized"`), issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"a test":            {payment: model(operation(1001, 0, "100.5", `,"TestMode":true`)), want: "ignore"},
		"no answer":         {refund: `{"Success":false,"Message":"Try later"}`, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"an unread payment": {payment: `{"Success":false}`, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"refused key":       {status: 401, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return &service{answers: map[string]string{
					"/payments/get#2001": cmp.Or(test.refund, refundOperation("")), "/payments/get#1001": cmp.Or(test.payment, paid),
				}, status: map[string]int{"/payments/get#2001": test.status}}
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
				reply := resolve(t, executor, events.GetNotificationReferences()[0])
				if reply.GetIssue().GetKind() != test.issue {
					t.Fatalf("reply = %v", reply)
				}
				items := reply.GetOperations().GetItems()
				switch test.want {
				case "order":
					order := items[0].GetOrder()
					refunds := order.GetRefunds()
					if order.GetExternalId() != "1001" || order.GetTotal() != "100.5" || order.GetUpdatedAt() != "2026-05-04T08:00:00Z" ||
						order.GetOccurredAt() != "2026-05-01T10:00:05Z" || len(refunds) != 1 || refunds[0].GetExternalId() != "2001" ||
						refunds[0].GetTotal() != "25.5" || refunds[0].GetOccurredAt() != "2026-05-04T08:00:00Z" {
						t.Errorf("order = %v", order)
					}
				case "ignore":
					if items[0].GetIgnore() == nil {
						t.Errorf("items = %v", items)
					}
				case "gone":
					if reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
						t.Errorf("reply = %v", reply)
					}
				}
			})
		})
	}
}

// A refund notified again once it is completed is not taken for the first notification.
func TestARefundNotifiedTwice(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *service) {
		var ids []string
		for _, body := range []string{refundForm(), refundForm("Status", "Completed")} {
			events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
			ids = append(ids, events.GetNotificationReferences()[0].GetDeliveryId())
		}
		if ids[0] == ids[1] {
			t.Errorf("delivery ids = %v", ids)
		}
	})
}

// A Confirm names neither the kind of operation nor the bank, and can come long after the payment was
// made.
func TestConfirm(t *testing.T) {
	body := payment("OperationType", "", "GatewayName", "")
	for name, test := range map[string]struct {
		answer string
		issue  v1.IssueKind
		want   string
	}{
		"recorded":          {answer: model(operation(1001, 0, "90", `,"ConfirmDateIso":"2026-05-07T12:00:00"`)), want: "order"},
		"not yet confirmed": {answer: model(operation(1001, 0, "90", `,"Status":"Authorized"`)), issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"a test":            {answer: model(operation(1001, 0, "90", `,"TestMode":true`)), want: "ignore"},
		"unknown":           {answer: `{"Success":false,"Message":"Not found"}`, want: "gone"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{answers: map[string]string{"/payments/get#1001": test.answer}} },
				func(t *testing.T, executor integrations.Executor, _ *service) {
					events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
					reference := events.GetNotificationReferences()[0]
					if reference.GetDeliveryId() != "paid:1001" || reference.GetPerson().GetEmail() != "ada@example.com" {
						t.Fatalf("reference = %v", reference)
					}
					reply := resolve(t, executor, reference)
					if reply.GetIssue().GetKind() != test.issue {
						t.Fatalf("reply = %v", reply)
					}
					items := reply.GetOperations().GetItems()
					switch test.want {
					case "order":
						order := items[0].GetOrder()
						if order.GetExternalId() != "1001" || order.GetTotal() != "90" || order.GetOccurredAt() != "2026-05-07T12:00:00Z" ||
							order.GetUpdatedAt() != "2026-05-07T12:00:00Z" || len(order.GetRefunds()) != 0 {
							t.Errorf("order = %v", order)
						}
					case "ignore":
						if items[0].GetIgnore() == nil {
							t.Errorf("items = %v", items)
						}
					case "gone":
						if reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
							t.Errorf("reply = %v", reply)
						}
					}
				})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) *v1.TopicSubscriptionResponse {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
		TopicId: "payments", Url: address, Active: active,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func present(enabled bool, url string) string {
	return fmt.Sprintf(`{"Success":true,"Model":{"IsEnabled":%t,"Address":%q,"HttpMethod":"POST","Encoding":"UTF8","Format":"CloudPayments"}}`, enabled, url)
}

func TestSubscriptions(t *testing.T) {
	get := func(kind string) string { return "/site/notifications/" + kind + "/get" }
	all := func(answer string) map[string]string {
		out := map[string]string{}
		for _, kind := range []string{"pay", "fail", "confirm", "refund", "recurrent"} {
			out[get(kind)] = answer
		}
		return out
	}
	for name, test := range map[string]struct {
		answers map[string]string
		status  map[string]int
		active  bool
		issue   v1.IssueKind
		updated []string
	}{
		"registered":      {active: true, updated: []string{"confirm", "fail", "pay", "recurrent", "refund"}},
		"already there":   {active: true, answers: all(present(true, address))},
		"another's":       {active: true, answers: map[string]string{get("refund"): present(true, "https://example.com/theirs")}, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"an unused one":   {active: true, answers: all(present(false, "https://example.com/old")), updated: []string{"confirm", "fail", "pay", "recurrent", "refund"}},
		"released":        {answers: map[string]string{get("pay"): present(true, address), get("fail"): present(true, "https://example.com/theirs")}, updated: []string{"pay"}},
		"throttled":       {active: true, status: map[string]int{get("fail"): 429}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a refused write": {active: true, answers: map[string]string{"/site/notifications/pay/update": `{"Success":false}`}, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, updated: []string{"pay"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{answers: test.answers, status: test.status} },
				func(t *testing.T, executor integrations.Executor, s *service) {
					reply := subscribe(t, executor, test.active)
					var updated []string
					for kind, body := range s.updates {
						updated = append(updated, kind)
						want := `{"IsEnabled":true,"Address":"` + address + `","HttpMethod":"POST","Encoding":"UTF8","Format":"CloudPayments"}`
						if !test.active {
							want = `{"IsEnabled":false}`
						}
						if strings.TrimSpace(body) != want {
							t.Errorf("%s was written %s", kind, body)
						}
					}
					slices.Sort(updated)
					if reply.GetIssue().GetKind() != test.issue || !slices.Equal(updated, test.updated) {
						t.Errorf("reply = %v, updated %v", reply, updated)
					}
					if kept := reply.GetVerificationSettings()["apiSecret"]; (len(updated) > 0 || test.issue == 0) && test.active && kept != secret {
						t.Errorf("kept %q", kept)
					}
				})
		})
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	reply, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
		StreamId: "payments", SyncMode: "all", Checkpoint: checkpoint,
		Window: &v1.ImportReadWindow{OccurredBefore: "2026-06-01T00:00:00Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestImport(t *testing.T) {
	// A full page, then one with a refund of a payment on the first.
	rows := []string{
		operation(1, 0, "10", ""), operation(2, 0, "10", `,"TestMode":true`), operation(3, 0, "10", `,"Status":"Declined"`),
		operation(4, 0, "10", `,"Email":""`), operation(5, 2, "10", ""), operation(6, 0, "0", ""),
	}
	for id := len(rows) + 1; id <= 100; id++ {
		rows = append(rows, operation(id, 0, "10", `,"Status":"Authorized"`))
	}
	open := func() *service {
		return &service{answers: map[string]string{
			"/v2/payments/list#1": model("[" + strings.Join(rows, ",") + "]"),
			"/v2/payments/list#2": model("[" + operation(101, 1, "4.00", `,"OriginalTransactionId":1`) + "," +
				operation(102, 1, "4.00", `,"OriginalTransactionId":999`) + "]"),
			"/payments/get#1":   model(operation(1, 0, "10", "")),
			"/payments/get#999": `{"Success":false,"Message":"Not found"}`,
		}}
	}
	each(t, open, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, nil)
		if first.GetComplete() || string(first.GetCheckpoint()) != "2:0" || len(first.GetOperations()) != 2 ||
			first.GetOperations()[0].GetEvent().GetOrder().GetUpdatedAt() != "2026-05-01T10:00:05Z" ||
			first.GetOperations()[1].GetSkipped().GetExternalId() != "6" {
			t.Fatalf("first = %v", first)
		}
		second := read(t, executor, first.GetCheckpoint())
		if !second.GetComplete() || len(second.GetOperations()) != 2 || second.GetOperations()[1].GetSkipped().GetExternalId() != "102" {
			t.Fatalf("second = %v", second)
		}
		order := second.GetOperations()[0].GetEvent().GetOrder()
		if order.GetExternalId() != "1" || order.GetRefunds()[0].GetExternalId() != "101" || order.GetRefunds()[0].GetTotal() != "4.00" {
			t.Errorf("order = %v", order)
		}
	})
}

func TestImportStopsBetweenRefundReads(t *testing.T) {
	var rows []string
	answers := map[string]string{}
	for i := range 25 {
		rows = append(rows, operation(200+i, 1, "1", fmt.Sprintf(`,"OriginalTransactionId":%d`, 1+i)))
		answers[fmt.Sprintf("/payments/get#%d", 1+i)] = model(operation(1+i, 0, "10", ""))
	}
	answers["/v2/payments/list#1"] = model("[" + strings.Join(rows, ",") + "]")
	each(t, func() *service { return &service{answers: answers} }, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, nil)
		if first.GetComplete() || string(first.GetCheckpoint()) != "1:20" || len(first.GetOperations()) != 20 {
			t.Fatalf("first = %v", first)
		}
		if second := read(t, executor, first.GetCheckpoint()); !second.GetComplete() || len(second.GetOperations()) != 5 {
			t.Fatalf("second = %v", second)
		}
	})
}

func TestImportRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		answer string
		issue  v1.IssueKind
	}{
		"refused key": {status: 401, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no success":  {answer: `{"Success":false}`, issue: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := &service{status: map[string]int{"/v2/payments/list#1": test.status}}
				if test.answer != "" {
					s.answers = map[string]string{"/v2/payments/list#1": test.answer}
				}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				if reply := read(t, executor, nil); reply.GetIssue().GetKind() != test.issue || reply.GetComplete() {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

// The window bounds when an order occurred, a refund can share a page with its payment, and only a
// completed one is of money returned. The listing need not give a refund a Type.
func TestImportRows(t *testing.T) {
	refund := func(id int, more string) string {
		return fmt.Sprintf(`{"TransactionId":%d,"Amount":4,"Status":"Completed","TestMode":false,"OriginalTransactionId":1,
			"CreatedDateIso":"2026-05-02T10:00:00"%s}`, id, more)
	}
	rows := []string{
		operation(1, 0, "10", ""),
		refund(101, ""),
		refund(102, `,"Status":"Declined"`),
		refund(103, `,"Status":"Authorized"`),
		refund(104, `,"TestMode":true`),
		operation(105, 2, "4", `,"OriginalTransactionId":1`),
		refund(106, `,"CreatedDateIso":"2026-06-01T00:00:00"`),
		operation(2, 0, "10", `,"CreatedDateIso":"2026-05-31T23:00:00","ConfirmDateIso":"2026-06-01T00:00:00"`),
		operation(3, 0, "10", `,"CreatedDateIso":"2026-06-02T00:00:00","ConfirmDateIso":""`),
		operation(4, 0, "10", `,"ConfirmDateIso":"2026-05-09T10:00:00"`),
	}
	each(t, func() *service {
		return &service{answers: map[string]string{"/v2/payments/list#1": model("[" + strings.Join(rows, ",") + "]")}}
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := read(t, executor, nil)
		var got []string
		for _, operation := range reply.GetOperations() {
			order := operation.GetEvent().GetOrder()
			line := order.GetExternalId() + " " + order.GetOccurredAt()
			for _, refund := range order.GetRefunds() {
				line += " -" + refund.GetExternalId()
			}
			got = append(got, line)
		}
		want := []string{"1 2026-05-01T10:00:05Z", "1 2026-05-01T10:00:05Z -101", "4 2026-05-09T10:00:00Z"}
		if !reply.GetComplete() || !slices.Equal(got, want) || len(s.sent) != 1 {
			t.Errorf("reply = %v, got %q, sent %v", reply, got, s.sent)
		}
	})
}

// Only the documented answer says there is no such payment: a refund is not skipped for any other.
func TestImportKeepsARefundOfAnUnreadPayment(t *testing.T) {
	each(t, func() *service {
		return &service{answers: map[string]string{
			"/v2/payments/list#1": model("[" + operation(101, 1, "4.00", `,"OriginalTransactionId":1`) + "]"),
			"/payments/get#1":     `{"Success":false,"Message":"Try later"}`,
		}}
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		reply := read(t, executor, nil)
		if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || reply.GetComplete() || len(reply.GetOperations()) != 0 {
			t.Errorf("reply = %v", reply)
		}
	})
}

// A refund that CloudPayments does not find is not lost: the signed notification stands for it where
// it cannot be of an SBP refund still being made.
func TestARefundThatIsNotFound(t *testing.T) {
	const gone = `{"Success":false,"Message":"Not found"}`
	card := model(operation(1001, 0, "100.5", `,"CardLastFour":"4242"`))
	noCard := model(operation(1001, 0, "100.5", ""))
	unavailable := v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	for name, test := range map[string]struct {
		fields        []string
		payment, want string
		issue         v1.IssueKind
	}{
		"completed":                 {fields: []string{"Status", "Completed", "PaymentMethod", "Sbp"}, payment: noCard, want: "order"},
		"a card method":             {fields: []string{"PaymentMethod", "TinkoffPay"}, payment: noCard, want: "order"},
		"no method on a card":       {payment: card, want: "order"},
		"no method, no card":        {payment: noCard, issue: unavailable},
		"by SBP with no status":     {fields: []string{"PaymentMethod", "Sbp"}, payment: card, issue: unavailable},
		"of a test payment":         {payment: model(operation(1001, 0, "100.5", `,"TestMode":true`)), want: "ignore"},
		"of an unfound one as well": {payment: gone, issue: unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				return &service{answers: map[string]string{"/payments/get#2001": gone, "/payments/get#1001": test.payment}}
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				body := refundForm(test.fields...)
				events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
				reply := resolve(t, executor, events.GetNotificationReferences()[0])
				if reply.GetIssue().GetKind() != test.issue || reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_UNSPECIFIED {
					t.Fatalf("reply = %v", reply)
				}
				items := reply.GetOperations().GetItems()
				switch test.want {
				case "order":
					refunds := items[0].GetOrder().GetRefunds()
					if len(refunds) != 1 || refunds[0].GetExternalId() != "2001" || refunds[0].GetTotal() != "30.00" ||
						refunds[0].GetOccurredAt() != "2026-05-03T09:00:00Z" {
						t.Errorf("items = %v", items)
					}
				case "ignore":
					if len(items) != 1 || items[0].GetIgnore() == nil {
						t.Errorf("items = %v", items)
					}
				}
			})
		})
	}
}

func TestARefundThatSaysNothingOfTestModeIsRecorded(t *testing.T) {
	each(t, func() *service {
		return &service{answers: map[string]string{
			"/payments/get#2001": model(`{"TransactionId":2001,"Amount":30,"Status":"Completed","CreatedDateIso":"2026-05-03T09:00:00"}`),
			"/payments/get#1001": model(operation(1001, 0, "100.5", "")),
		}}
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		body := refundForm()
		events := acknowledged(t, callback(t, executor, body, sign(body, secret)))
		items := resolve(t, executor, events.GetNotificationReferences()[0]).GetOperations().GetItems()
		if len(items) != 1 || len(items[0].GetOrder().GetRefunds()) != 1 {
			t.Errorf("items = %v", items)
		}
	})
}

func TestAPageWithoutItsList(t *testing.T) {
	listing := func(body string) func() *service {
		return func() *service { return &service{answers: map[string]string{"/v2/payments/list#1": body}} }
	}
	for _, body := range []string{`{"Success":true}`, model(`null`)} {
		each(t, listing(body), func(t *testing.T, executor integrations.Executor, _ *service) {
			reply, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
				Account:  &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
				StreamId: "payments", SyncMode: "all", Window: &v1.ImportReadWindow{OccurredBefore: "2026-06-01T00:00:00Z"},
			})
			if err == nil || reply.GetComplete() {
				t.Errorf("%s: reply = %v, %v", body, reply, err)
			}
		})
	}
	each(t, listing(model(`[]`)), func(t *testing.T, executor integrations.Executor, _ *service) {
		if reply := read(t, executor, nil); reply.GetIssue() != nil || !reply.GetComplete() {
			t.Errorf("an empty list: %v", reply)
		}
	})
}
