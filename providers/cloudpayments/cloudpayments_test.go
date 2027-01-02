package cloudpayments_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/cloudpayments"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	public  = "pk_example"
	secret  = "example-api-secret"
	address = "https://app.example.com/hooks/abc"

	// notFound is the documented answer about an operation the site does not have.
	notFound = `{"Success":false,"Message":"Not found"}`
	tryLater = `{"Success":false,"Message":"Try later"}`

	unavailable = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
)

var credentials = map[string]string{"publicId": public, "apiSecret": secret}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// service answers by path, or by path and page, and keeps what it was sent.
type service struct {
	// secret is the API Secret it takes, the one of credentials when empty.
	secret  string
	answers map[string]string
	status  map[string]int
	sent    []string
	updates []update
}

// update is what one notification of the site was set to.
type update struct{ kind, body string }

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	taken := s.secret
	if taken == "" {
		taken = secret
	}
	user, password, sent := req.BasicAuth()
	if req.Method != http.MethodPost || req.URL.Scheme != "https" || req.URL.Host != "api.cloudpayments.ru" || !sent || user != public || password != taken {
		s.sent = append(s.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return nil, errors.New("unexpected request")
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
		s.sent = append(s.sent, "unexpected listing "+string(body))
		return nil, errors.New("unexpected listing")
	}
	key := req.URL.Path
	switch {
	case input.PageNumber > 0:
		key += "#" + strconv.Itoa(input.PageNumber)
	case input.TransactionId > 0:
		key += "#" + strconv.Itoa(input.TransactionId)
	}
	s.sent = append(s.sent, key)
	if strings.HasSuffix(req.URL.Path, "/update") {
		s.updates = append(s.updates, update{kind: strings.Split(req.URL.Path, "/")[3], body: string(body)})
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

// each runs a test against the adapter embedded and over gRPC, with a service of its own that starts as given.
func each(t *testing.T, given service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			s := given
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(cloudpayments.New(&http.Client{Transport: &s})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, &s)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, version uint32, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: version, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return reply
}

func TestConnections(t *testing.T) {
	const keyRefused = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	for name, test := range map[string]struct {
		account map[string]string
		status  int
		access  v1.CheckState
		issue   v1.IssueKind
		id      string
		sent    []string
	}{
		"connected": {
			account: credentials, access: v1.CheckState_CHECK_STATE_AVAILABLE, id: public, sent: []string{"/test", "/site/notifications/pay/get"},
		},
		"no secret":     {account: map[string]string{"publicId": public}, access: v1.CheckState_CHECK_STATE_UNAVAILABLE, issue: keyRefused},
		"a refused key": {account: credentials, status: 401, access: v1.CheckState_CHECK_STATE_UNAVAILABLE, issue: keyRefused, sent: []string{"/test"}},
		"throttled": {
			account: credentials, status: 429, access: v1.CheckState_CHECK_STATE_UNKNOWN, issue: v1.IssueKind_ISSUE_KIND_THROTTLED, sent: []string{"/test"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{status: map[string]int{"/test": test.status}}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := check(t, executor, cloudpayments.SettingsVersion, test.account)
				assert.Equal(t, test.access, reply.GetAccess())
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.Equal(t, test.id, reply.GetAccountId())
				assert.Equal(t, test.sent, s.sent)
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(cloudpayments.New(&http.Client{Transport: &service{secret: "example"}})))
	integrationstest.SettingsVersions(t, registry, cloudpayments.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report := check(t, executor, version, example.Account)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, public, report.GetAccountId())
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
	require.NoError(t, err)
	return reply
}

// A signature made with no key is right for a source whose secret is not saved.
func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	each(t, service{}, func(t *testing.T, executor integrations.Executor, _ *service) {
		body := payment()
		reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
			Account: &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion}, Method: http.MethodPost, Url: address,
			Body:    []byte(body),
			Headers: []*v1.CallbackHeader{{Name: "Content-HMAC", Values: [][]byte{[]byte(sign(body, ""))}}},
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
		assert.Nil(t, reply.GetResult())
	})
}

// notify delivers a signed notification and checks the answer CloudPayments takes it by.
func notify(t *testing.T, executor integrations.Executor, body string) *v1.BusinessEvents {
	t.Helper()
	reply := callback(t, executor, body, sign(body, secret))
	require.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, reply.GetOutcome())
	ack := reply.GetAcknowledgement()
	assert.EqualValues(t, http.StatusOK, ack.GetStatusCode())
	assert.Equal(t, "application/json", ack.GetContentType())
	jsontest.Same(t, ack.GetBody(), `{"code":0}`)
	return reply.GetBusinessEvents()
}

// refer delivers a notification that is read later, and gives its reference.
func refer(t *testing.T, executor integrations.Executor, body string) *v1.NotificationReference {
	t.Helper()
	references := notify(t, executor, body).GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

// form is a body of these fields. A later value replaces an earlier one, and an empty one takes the field out.
func form(pairs ...string) string {
	values := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
		if pairs[i+1] == "" {
			values.Del(pairs[i])
		}
	}
	return values.Encode()
}

// payment is a Pay with the fields given over its own.
func payment(pairs ...string) string {
	return form(append([]string{
		"TransactionId", "1001", "Amount", "100.50", "Currency", "RUB", "DateTime", "2026-05-01 10:00:00", "TestMode", "0", "Status", "Completed",
		"OperationType", "Payment", "GatewayName", "Example", "Email", "ada@example.com", "AccountId", "user-1",
	}, pairs...)...)
}

// decline is a Fail with the fields given over its own.
func decline(pairs ...string) string {
	return form(append([]string{
		"TransactionId", "1002", "Amount", "50.00", "Currency", "RUB", "DateTime", "2026-05-02 10:00:00", "TestMode", "0",
		"ReasonCode", "5051", "Reason", "InsufficientFunds", "OperationType", "Payment", "Email", "ada@example.com",
		"InvoiceId", "A-1", "SubscriptionId", "sc_1",
	}, pairs...)...)
}

// refundForm is a Refund with the fields given over its own.
func refundForm(pairs ...string) string {
	return form(append([]string{
		"TransactionId", "2001", "PaymentTransactionId", "1001", "Amount", "30.00", "DateTime", "2026-05-03 09:00:00",
		"OperationType", "Refund", "Email", "ada@example.com",
	}, pairs...)...)
}

func subscriptionForm(status, successful string) string {
	return form("Id", "sc_1", "AccountId", "user-1", "Email", "ada@example.com", "Amount", "399.00", "Currency", "RUB",
		"Interval", "Month", "Period", "2", "Status", status, "SuccessfulTransactionsNumber", successful,
		"FailedTransactionsNumber", "1", "NextTransactionDate", "2026-06-01 10:00:00")
}

func TestAPaymentIsAnOrder(t *testing.T) {
	each(t, service{}, func(t *testing.T, executor integrations.Executor, _ *service) {
		assert.Empty(t, cmp.Diff(&v1.BusinessEvents{
			DeliveryId: "paid:1001",
			Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: &v1.Order{
				ExternalId: "1001", OccurredAt: "2026-05-01T10:00:00Z", UpdatedAt: "2026-05-01T10:00:00Z",
				Currency: "RUB", Total: "100.50", Email: "ada@example.com",
			}}}},
		}, notify(t, executor, payment()), protocmp.Transform()))
	})
}

func TestANotificationThatReportsNothing(t *testing.T) {
	for name, test := range map[string]struct{ body, reason string }{
		"an authorization":  {payment("Status", "Authorized"), "the money is not received yet"},
		"a test":            {payment("TestMode", "1"), "a test payment is not reported"},
		"no test mode":      {payment("TestMode", ""), "a test payment is not reported"},
		"a payout":          {payment("OperationType", "CardPayout"), "money paid out is not a payment"},
		"a check":           {payment("GatewayName", ""), "a check is not a payment"},
		"no email":          {payment("Email", ""), "the payment has no email address"},
		"a test decline":    {decline("TestMode", "1"), "a test payment is not reported"},
		"a cancel":          {form("TransactionId", "1001", "Amount", "100.50", "DateTime", "2026-05-01 10:00:00"), "a released authorization was never counted"},
		"a renewal":         {subscriptionForm("Active", "3"), "the subscription goes on"},
		"a payout refunded": {refundForm("OperationType", "CardPayout"), "money paid out is not a refund"},
		"a declined refund": {refundForm("Status", "Declined"), "the refund is not completed"},
		"a pending refund":  {refundForm("Status", "Authorized"), "the refund is not completed"},
		"a past due one":    {subscriptionForm("PastDue", "3"), "the subscription's status is not one that is reported"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{}, func(t *testing.T, executor integrations.Executor, _ *service) {
				events := notify(t, executor, test.body)
				require.Len(t, events.GetOperations(), 1)
				assert.Equal(t, test.reason, events.GetOperations()[0].GetIgnore().GetReason())
				assert.NotEmpty(t, events.GetDeliveryId())
				assert.Empty(t, events.GetNotificationReferences())
			})
		})
	}
}

func TestRefusedCallbacks(t *testing.T) {
	const (
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	signed := func(body string) [2]string { return [2]string{body, sign(body, secret)} }
	for name, test := range map[string]struct {
		// sent is the body and its signature.
		sent [2]string
		want v1.CallbackOutcome
	}{
		"another secret":     {[2]string{payment(), sign(payment(), "other")}, unauthentic},
		"a changed body":     {[2]string{payment("Amount", "1.00"), sign(payment(), secret)}, unauthentic},
		"no signature":       {[2]string{payment(), ""}, unauthentic},
		"not a form":         {signed("%zz"), malformed},
		"no transaction":     {signed(payment("TransactionId", "")), malformed},
		"a bad amount":       {signed(payment("Amount", "1e3")), malformed},
		"a bad refund":       {signed(refundForm("PaymentTransactionId", "x")), malformed},
		"a bad subscription": {signed(subscriptionForm("Active", "?")), malformed},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{}, func(t *testing.T, executor integrations.Executor, _ *service) {
				reply := callback(t, executor, test.sent[0], test.sent[1])
				assert.Equal(t, test.want, reply.GetOutcome())
				assert.Nil(t, reply.GetResult())
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, reference *v1.NotificationReference) *v1.ResolveNotificationResponse {
	t.Helper()
	reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account:   &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
		Reference: reference,
	})
	require.NoError(t, err)
	return reply
}

// recorded is the answer about a reference that is an order.
func recorded(order *v1.Order) *v1.ResolveNotificationResponse {
	return only(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}})
}

// ignored is the answer about a reference that reports nothing.
func ignored(reason string) *v1.ResolveNotificationResponse {
	return only(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func only(item *v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{item}},
	}}
}

// gone is the answer about a reference whose operation is not there.
func gone() *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
		Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
	}}
}

// refused is the answer about a reference that could not be read.
func refused(kind v1.IssueKind) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind}}
}

func TestEvents(t *testing.T) {
	for name, test := range map[string]struct{ body, id, action, properties string }{
		"a decline": {decline(), "failed:1002", "Payment Failed",
			`{"amountDue":50.00,"currency":"RUB","invoiceId":"1002","invoiceNumber":"A-1","subscriptionId":"sc_1","total":50.00}`},
		"a first payment": {subscriptionForm("Active", "1"), "started:sc_1", "Subscription Started",
			`{"currency":"RUB","currentPeriodEndsAt":"2026-06-01T10:00:00Z","interval":"month","intervalCount":2,"status":"active","subscriptionId":"sc_1","unitAmount":399.00}`},
		"a rejected subscription": {subscriptionForm("Rejected", "3"), "canceled:sc_1", "Subscription Canceled",
			`{"cancellationReason":"Rejected","currency":"RUB","interval":"month","intervalCount":2,"status":"canceled","subscriptionId":"sc_1","unitAmount":399.00}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{}, func(t *testing.T, executor integrations.Executor, s *service) {
				reference := refer(t, executor, test.body)
				assert.Equal(t, "ada@example.com", reference.GetPerson().GetEmail())
				assert.Equal(t, test.id, reference.GetDeliveryId())
				items := resolve(t, executor, reference).GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, test.id, items[0].GetMessageId())
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com"}`)
				assert.Equal(t, test.id, items[1].GetMessageId())
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), test.properties)
				assert.Empty(t, s.sent)
			})
		})
	}
}

// over is an object with the fields of more over its own.
func over(own object, more []object) object {
	for _, fields := range more {
		maps.Copy(own, fields)
	}
	return own
}

// operation is one as /payments/get and /v2/payments/list tell it, with the fields given over its own.
func operation(id, kind int, amount string, more ...object) object {
	return over(object{
		"PublicId": public, "TransactionId": id, "Type": kind, "Amount": json.Number(amount), "Currency": "RUB", "Email": "ada@example.com",
		"Status": "Completed", "TestMode": false, "OriginalTransactionId": nil, "CreatedDateIso": "2026-05-01T10:00:00",
		"AuthDateIso": "2026-05-01T10:00:02", "ConfirmDateIso": "2026-05-01T10:00:05",
	}, more)
}

// refundOperation is the refund of payment 1001 as /payments/get tells it. The reference names no Type
// for a refund.
func refundOperation(more ...object) object {
	return over(object{
		"PublicId": public, "TransactionId": 2001, "Amount": json.Number("25.5"), "Currency": "RUB", "Status": "Completed", "TestMode": false,
		"OriginalTransactionId": 1001, "CreatedDateIso": "2026-05-03T09:00:00", "ConfirmDateIso": "2026-05-04T08:00:00",
	}, more)
}

// model is a successful answer that holds value.
func model(value any) string { return jsontest.Of(object{"Success": true, "Model": value}) }

// refundedOrder is the order of payment 1001 with the refund 2001.
func refundedOrder(at, total string) *v1.Order {
	return &v1.Order{
		ExternalId: "1001", OccurredAt: "2026-05-01T10:00:05Z", UpdatedAt: at, Currency: "RUB", Total: "100.5", Email: "ada@example.com",
		Refunds: []*v1.OrderRefund{{ExternalId: "2001", OccurredAt: at, Total: total}},
	}
}

func TestRefunds(t *testing.T) {
	const refundRead, paymentRead = "/payments/get#2001", "/payments/get#1001"
	both := []string{refundRead, paymentRead}
	for name, test := range map[string]struct {
		// refund and payment are the answers about each, when it is not a completed one.
		refund, payment string
		status          int
		want            *v1.ResolveNotificationResponse
		sent            []string
	}{
		"recorded": {want: recorded(refundedOrder("2026-05-04T08:00:00Z", "25.5")), sent: both},
		"declined": {
			refund: model(refundOperation(object{"Status": "Declined"})), want: ignored("the operation was declined"), sent: []string{refundRead},
		},
		"pending": {refund: model(refundOperation(object{"Status": "Authorized"})), want: refused(unavailable), sent: []string{refundRead}},
		"a test": {
			payment: model(operation(1001, 0, "100.5", object{"TestMode": true})), want: ignored("a test or a payout is not reported"), sent: both,
		},
		"no answer":         {refund: tryLater, want: refused(unavailable), sent: []string{refundRead}},
		"an unread payment": {payment: `{"Success":false}`, want: refused(unavailable), sent: both},
		"refused key":       {status: 401, want: refused(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), sent: []string{refundRead}},
	} {
		t.Run(name, func(t *testing.T) {
			answers := map[string]string{refundRead: model(refundOperation()), paymentRead: model(operation(1001, 0, "100.5"))}
			if test.refund != "" {
				answers[refundRead] = test.refund
			}
			if test.payment != "" {
				answers[paymentRead] = test.payment
			}
			given := service{answers: answers, status: map[string]int{refundRead: test.status}}
			each(t, given, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := resolve(t, executor, refer(t, executor, refundForm()))
				assert.Empty(t, cmp.Diff(test.want, reply, protocmp.Transform()))
				assert.Equal(t, test.sent, s.sent)
			})
		})
	}
}

// A refund notified again once it is completed is not taken for the first notification.
func TestARefundNotifiedTwice(t *testing.T) {
	each(t, service{}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := refer(t, executor, refundForm()).GetDeliveryId()
		second := refer(t, executor, refundForm("Status", "Completed")).GetDeliveryId()
		assert.NotEmpty(t, first)
		assert.NotEmpty(t, second)
		assert.NotEqual(t, first, second)
	})
}

// A Confirm names neither the kind of operation nor the bank, and can come long after the payment was
// made.
func TestConfirm(t *testing.T) {
	for name, test := range map[string]struct {
		answer string
		want   *v1.ResolveNotificationResponse
	}{
		"recorded": {model(operation(1001, 0, "90", object{"ConfirmDateIso": "2026-05-07T12:00:00"})), recorded(&v1.Order{
			ExternalId: "1001", OccurredAt: "2026-05-07T12:00:00Z", UpdatedAt: "2026-05-07T12:00:00Z", Currency: "RUB", Total: "90", Email: "ada@example.com",
		})},
		"not yet confirmed": {model(operation(1001, 0, "90", object{"Status": "Authorized"})), refused(unavailable)},
		"a test":            {model(operation(1001, 0, "90", object{"TestMode": true})), ignored("a test or a payout is not reported")},
		"unknown":           {notFound, gone()},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{answers: map[string]string{"/payments/get#1001": test.answer}}, func(t *testing.T, executor integrations.Executor, s *service) {
				reference := refer(t, executor, payment("OperationType", "", "GatewayName", ""))
				assert.Equal(t, "paid:1001", reference.GetDeliveryId())
				assert.Equal(t, "ada@example.com", reference.GetPerson().GetEmail())
				assert.Empty(t, cmp.Diff(test.want, resolve(t, executor, reference), protocmp.Transform()))
				assert.Equal(t, []string{"/payments/get#1001"}, s.sent)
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
	require.NoError(t, err)
	return reply
}

// notification is one of the site as it is when it sends to url, or did before it was turned off.
func notification(enabled bool, url string) object {
	return object{"IsEnabled": enabled, "Address": url, "HttpMethod": "POST", "Encoding": "UTF8", "Format": "CloudPayments"}
}

func TestSubscriptions(t *testing.T) {
	const theirs = "https://example.com/theirs"
	kinds := []string{"pay", "fail", "confirm", "refund", "recurrent"}
	get := func(kind string) string { return "/site/notifications/" + kind + "/get" }
	all := func(answer string) map[string]string {
		return lo.SliceToMap(kinds, func(kind string) (string, string) { return get(kind), answer })
	}
	for name, test := range map[string]struct {
		answers map[string]string
		status  map[string]int
		active  bool
		issue   v1.IssueKind
		updated []string
		// kept says that the secret is saved: an address may be in use from here on.
		kept bool
	}{
		"registered":    {active: true, updated: kinds, kept: true},
		"already there": {active: true, answers: all(model(notification(true, address))), kept: true},
		"another's": {
			active: true, answers: map[string]string{get("refund"): model(notification(true, theirs))}, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		},
		"an unused one": {active: true, answers: all(model(notification(false, "https://example.com/old"))), updated: kinds, kept: true},
		"released": {
			answers: map[string]string{get("pay"): model(notification(true, address)), get("fail"): model(notification(true, theirs))}, updated: []string{"pay"},
		},
		"throttled": {active: true, status: map[string]int{get("fail"): 429}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a refused write": {
			active: true, answers: map[string]string{"/site/notifications/pay/update": `{"Success":false}`}, issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
			updated: []string{"pay"}, kept: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{answers: test.answers, status: test.status}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := subscribe(t, executor, test.active)
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				want := object{"IsEnabled": false}
				if test.active {
					want = notification(true, address)
				}
				var updated []string
				for _, update := range s.updates {
					updated = append(updated, update.kind)
					jsontest.Same(t, []byte(update.body), jsontest.Of(want))
				}
				assert.Equal(t, test.updated, updated)
				if test.kept {
					assert.Equal(t, map[string]string{"apiSecret": secret}, reply.GetVerificationSettings())
				} else {
					assert.Empty(t, reply.GetVerificationSettings())
				}
			})
		})
	}
}

func importRequest(checkpoint string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: public, Access: integrations.ByCredentials(credentials)},
		StreamId: "payments", SyncMode: "all", Checkpoint: []byte(checkpoint),
		Window: &v1.ImportReadWindow{OccurredBefore: "2026-06-01T00:00:00Z"},
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	reply, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint))
	require.NoError(t, err)
	return reply
}

// imported is an order of the import.
func imported(order *v1.Order) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
		Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
	}}
}

// left is a record the import names but cannot return.
func left(id string) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
		Skipped: &v1.SkippedRecord{ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
	}}
}

func TestImport(t *testing.T) {
	// A full page, then one with a refund of a payment on the first.
	rows := list{
		operation(1, 0, "10"), operation(2, 0, "10", object{"TestMode": true}), operation(3, 0, "10", object{"Status": "Declined"}),
		operation(4, 0, "10", object{"Email": ""}), operation(5, 2, "10"), operation(6, 0, "0"),
	}
	for id := len(rows) + 1; id <= 100; id++ {
		rows = append(rows, operation(id, 0, "10", object{"Status": "Authorized"}))
	}
	given := service{answers: map[string]string{
		"/v2/payments/list#1": model(rows),
		"/v2/payments/list#2": model(list{
			operation(101, 1, "4.00", object{"OriginalTransactionId": 1}), operation(102, 1, "4.00", object{"OriginalTransactionId": 999}),
		}),
		"/payments/get#1":   model(operation(1, 0, "10")),
		"/payments/get#999": notFound,
	}}
	order := func(refunds ...*v1.OrderRefund) *v1.ImportOperation {
		const at = "2026-05-01T10:00:05Z"
		return imported(&v1.Order{ExternalId: "1", OccurredAt: at, UpdatedAt: at, Currency: "RUB", Total: "10", Email: "ada@example.com", Refunds: refunds})
	}
	each(t, given, func(t *testing.T, executor integrations.Executor, s *service) {
		first := read(t, executor, "")
		assert.False(t, first.GetComplete())
		assert.Equal(t, "2:0", string(first.GetCheckpoint()))
		assert.Empty(t, cmp.Diff([]*v1.ImportOperation{order(), left("6")}, first.GetOperations(), protocmp.Transform()))

		second := read(t, executor, string(first.GetCheckpoint()))
		assert.True(t, second.GetComplete())
		refund := &v1.OrderRefund{ExternalId: "101", OccurredAt: "2026-05-01T10:00:05Z", Total: "4.00"}
		assert.Empty(t, cmp.Diff([]*v1.ImportOperation{order(refund), left("102")}, second.GetOperations(), protocmp.Transform()))
		assert.Equal(t, []string{"/v2/payments/list#1", "/v2/payments/list#2", "/payments/get#1", "/payments/get#999"}, s.sent)
	})
}

func TestImportStopsBetweenRefundReads(t *testing.T) {
	rows := list{}
	answers := map[string]string{}
	var all []string
	for i := range 25 {
		rows = append(rows, operation(200+i, 1, "1", object{"OriginalTransactionId": 1 + i}))
		answers["/payments/get#"+strconv.Itoa(1+i)] = model(operation(1+i, 0, "10"))
		all = append(all, strconv.Itoa(1+i)+" -"+strconv.Itoa(200+i))
	}
	answers["/v2/payments/list#1"] = model(rows)
	each(t, service{answers: answers}, func(t *testing.T, executor integrations.Executor, _ *service) {
		first := read(t, executor, "")
		assert.False(t, first.GetComplete())
		assert.Equal(t, "1:20", string(first.GetCheckpoint()))
		assert.Equal(t, all[:20], named(first))

		second := read(t, executor, string(first.GetCheckpoint()))
		assert.True(t, second.GetComplete())
		assert.Equal(t, all[20:], named(second))
	})
}

// named is each order of a page by its id, with the ids of its refunds.
func named(page *v1.ReadImportPageResponse) []string {
	var names []string
	for _, operation := range page.GetOperations() {
		order := operation.GetEvent().GetOrder()
		name := order.GetExternalId()
		for _, refund := range order.GetRefunds() {
			name += " -" + refund.GetExternalId()
		}
		names = append(names, name)
	}
	return names
}

func TestImportRefusals(t *testing.T) {
	const listing = "/v2/payments/list#1"
	for name, test := range map[string]struct {
		given service
		issue v1.IssueKind
	}{
		"refused key": {service{status: map[string]int{listing: 401}}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"no success":  {service{answers: map[string]string{listing: `{"Success":false}`}}, unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.given, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := read(t, executor, "")
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.False(t, reply.GetComplete())
				assert.Empty(t, reply.GetOperations())
				assert.Equal(t, []string{listing}, s.sent)
			})
		})
	}
}

// The window bounds when an order occurred, a refund can share a page with its payment, and only a
// completed one is of money returned. The listing need not give a refund a Type.
func TestImportRows(t *testing.T) {
	refund := func(id int, more ...object) object {
		return over(object{
			"TransactionId": id, "Amount": 4, "Status": "Completed", "TestMode": false, "OriginalTransactionId": 1, "CreatedDateIso": "2026-05-02T10:00:00",
		}, more)
	}
	rows := list{
		operation(1, 0, "10"),
		refund(101),
		refund(102, object{"Status": "Declined"}),
		refund(103, object{"Status": "Authorized"}),
		refund(104, object{"TestMode": true}),
		operation(105, 2, "4", object{"OriginalTransactionId": 1}),
		refund(106, object{"CreatedDateIso": "2026-06-01T00:00:00"}),
		operation(2, 0, "10", object{"CreatedDateIso": "2026-05-31T23:00:00", "ConfirmDateIso": "2026-06-01T00:00:00"}),
		operation(3, 0, "10", object{"CreatedDateIso": "2026-06-02T00:00:00", "ConfirmDateIso": ""}),
		operation(4, 0, "10", object{"ConfirmDateIso": "2026-05-09T10:00:00"}),
	}
	order := func(id, at, changed string, refunds ...*v1.OrderRefund) *v1.ImportOperation {
		return imported(&v1.Order{ExternalId: id, OccurredAt: at, UpdatedAt: changed, Currency: "RUB", Total: "10", Email: "ada@example.com", Refunds: refunds})
	}
	each(t, service{answers: map[string]string{"/v2/payments/list#1": model(rows)}}, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := read(t, executor, "")
		assert.True(t, reply.GetComplete())
		assert.Empty(t, cmp.Diff([]*v1.ImportOperation{
			order("1", "2026-05-01T10:00:05Z", "2026-05-01T10:00:05Z"),
			order("1", "2026-05-01T10:00:05Z", "2026-05-02T10:00:00Z", &v1.OrderRefund{ExternalId: "101", OccurredAt: "2026-05-02T10:00:00Z", Total: "4"}),
			order("4", "2026-05-09T10:00:00Z", "2026-05-09T10:00:00Z"),
		}, reply.GetOperations(), protocmp.Transform()))
		assert.Equal(t, []string{"/v2/payments/list#1"}, s.sent)
	})
}

// Only the documented answer says there is no such payment: a refund is not skipped for any other.
func TestImportKeepsARefundOfAnUnreadPayment(t *testing.T) {
	given := service{answers: map[string]string{
		"/v2/payments/list#1": model(list{operation(101, 1, "4.00", object{"OriginalTransactionId": 1})}),
		"/payments/get#1":     tryLater,
	}}
	each(t, given, func(t *testing.T, executor integrations.Executor, s *service) {
		reply := read(t, executor, "")
		assert.Equal(t, unavailable, reply.GetIssue().GetKind())
		assert.False(t, reply.GetComplete())
		assert.Empty(t, reply.GetOperations())
		assert.Equal(t, []string{"/v2/payments/list#1", "/payments/get#1"}, s.sent)
	})
}

// A refund that CloudPayments does not find is not lost: the signed notification stands for it where
// it cannot be of an SBP refund still being made.
func TestARefundThatIsNotFound(t *testing.T) {
	card := model(operation(1001, 0, "100.5", object{"CardLastFour": "4242"}))
	noCard := model(operation(1001, 0, "100.5"))
	order := recorded(refundedOrder("2026-05-03T09:00:00Z", "30.00"))
	for name, test := range map[string]struct {
		fields  []string
		payment string
		want    *v1.ResolveNotificationResponse
	}{
		"completed":                 {[]string{"Status", "Completed", "PaymentMethod", "Sbp"}, noCard, order},
		"a card method":             {[]string{"PaymentMethod", "TinkoffPay"}, noCard, order},
		"no method on a card":       {nil, card, order},
		"no method, no card":        {nil, noCard, refused(unavailable)},
		"by SBP with no status":     {[]string{"PaymentMethod", "Sbp"}, card, refused(unavailable)},
		"of a test payment":         {nil, model(operation(1001, 0, "100.5", object{"TestMode": true})), ignored("a test or a payout is not reported")},
		"of an unfound one as well": {nil, notFound, refused(unavailable)},
	} {
		t.Run(name, func(t *testing.T) {
			given := service{answers: map[string]string{"/payments/get#2001": notFound, "/payments/get#1001": test.payment}}
			each(t, given, func(t *testing.T, executor integrations.Executor, s *service) {
				reply := resolve(t, executor, refer(t, executor, refundForm(test.fields...)))
				assert.Empty(t, cmp.Diff(test.want, reply, protocmp.Transform()))
				assert.Equal(t, []string{"/payments/get#2001", "/payments/get#1001"}, s.sent)
			})
		})
	}
}

func TestARefundThatSaysNothingOfTestModeIsRecorded(t *testing.T) {
	given := service{answers: map[string]string{
		"/payments/get#2001": `{"Success":true,"Model":{"TransactionId":2001,"Amount":30,"Status":"Completed","CreatedDateIso":"2026-05-03T09:00:00"}}`,
		"/payments/get#1001": model(operation(1001, 0, "100.5")),
	}}
	each(t, given, func(t *testing.T, executor integrations.Executor, _ *service) {
		reply := resolve(t, executor, refer(t, executor, refundForm()))
		assert.Empty(t, cmp.Diff(recorded(refundedOrder("2026-05-03T09:00:00Z", "30")), reply, protocmp.Transform()))
	})
}

func TestAPageWithoutItsList(t *testing.T) {
	const listing = "/v2/payments/list#1"
	for name, body := range map[string]string{"missing": `{"Success":true}`, "null": `{"Success":true,"Model":null}`} {
		t.Run(name, func(t *testing.T) {
			each(t, service{answers: map[string]string{listing: body}}, func(t *testing.T, executor integrations.Executor, s *service) {
				reply, err := executor.ReadImportPage(t.Context(), importRequest(""))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.False(t, reply.GetComplete())
				assert.Equal(t, []string{listing}, s.sent)
			})
		})
	}
	t.Run("empty", func(t *testing.T) {
		each(t, service{answers: map[string]string{listing: `{"Success":true,"Model":[]}`}}, func(t *testing.T, executor integrations.Executor, _ *service) {
			reply := read(t, executor, "")
			assert.Nil(t, reply.GetIssue())
			assert.True(t, reply.GetComplete())
			assert.Empty(t, reply.GetOperations())
		})
	})
}

// The credentials can be replaced by those of another account than the one that was connected.
func TestAnotherAccountIsNotReached(t *testing.T) {
	another := &v1.Account{ProviderId: cloudpayments.ID, SettingsVersion: cloudpayments.SettingsVersion, Id: "pk_other", Access: integrations.ByCredentials(credentials)}
	for name, issue := range map[string]func(t *testing.T, executor integrations.Executor) (*v1.Issue, error){
		"import": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{Account: another, StreamId: "payments", SyncMode: "all", Window: &v1.ImportReadWindow{OccurredBefore: "2026-12-01T00:00:00Z"}})
			return page.GetIssue(), err
		},
		"subscription": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{Account: another, TopicId: "payments", Url: "https://example.com/hook", Active: true})
			return reply.GetIssue(), err
		},
		"notification": func(t *testing.T, executor integrations.Executor) (*v1.Issue, error) {
			reply, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: another, Reference: refer(t, executor, refundForm())})
			return reply.GetIssue(), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, service{}, func(t *testing.T, executor integrations.Executor, s *service) {
				got, err := issue(t, executor)
				require.NoError(t, err)
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, got.GetKind())
				assert.Empty(t, s.sent)
			})
		})
	}
}
