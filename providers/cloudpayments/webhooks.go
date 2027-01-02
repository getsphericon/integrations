package cloudpayments

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/webhookhmac"
	"github.com/samber/lo"
)

const (
	// signatureHeader signs the body as it is sent. X-Content-HMAC signs it URL-decoded.
	signatureHeader = "Content-HMAC"
	// The kinds of the references whose operations are read when resolved: a confirmed two-stage
	// payment, and a refund.
	confirmed  = "confirmed"
	refunded   = "refunded"
	timeLayout = "2006-01-02 15:04:05"
)

var (
	signature     = webhookhmac.Scheme{SignatureHeader: signatureHeader, Encoding: webhookhmac.Base64}
	transactionID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	currencyCode  = regexp.MustCompile(`^[A-Z]{3}$`)
	decimal       = regexp.MustCompile(`^(0|[1-9][0-9]{0,14})(\.[0-9]{1,8})?$`)
)

// money is an amount in the contract's form, when it is one and above zero.
func money(value string) (string, bool) {
	return value, decimal.MatchString(value) && strings.Trim(value, "0.") != ""
}

// accepted is the answer CloudPayments takes a notification by. Anything else is delivered again.
func accepted(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK, ContentType: "application/json", Body: []byte(`{"code":0}`)},
		Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
	}
}

// ignored takes a notification that reports nothing, so that it is not delivered again.
func ignored(body []byte, reason string) *v1.VerifyCallbackResponse {
	sum := sha256.Sum256(body)
	return accepted(&v1.BusinessEvents{
		DeliveryId: "ignored:" + hex.EncodeToString(sum[:]),
		Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	})
}

func referred(kind, object string, facts billing.Facts) (*v1.VerifyCallbackResponse, error) {
	verified, err := billing.Verified(kind, object, facts)
	if err != nil {
		return nil, err
	}
	return accepted(verified.GetBusinessEvents()), nil
}

// VerifyCallback reads a notification sent by POST. Every kind of one is signed alike and none names
// its kind, so it is told by the fields only it has.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Time{}) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	malformed := billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	form, err := url.ParseQuery(string(req.GetBody()))
	if req.GetMethod() != http.MethodPost || err != nil {
		return malformed, nil
	}
	body, id := req.GetBody(), form.Get("TransactionId")
	switch {
	case id == "" && form.Get("Id") != "" && form.Get("Interval") != "":
		return recurrent(body, form)
	case !transactionID.MatchString(id):
		return malformed, nil
	case form.Get("PaymentTransactionId") != "":
		return refund(body, form)
	case form.Get("ReasonCode") != "" && (form.Get("Status") == "" || form.Get("Status") == "Declined"):
		return failed(body, form)
	case form.Get("Status") == "":
		return ignored(body, "a released authorization was never counted"), nil
	// A Pay names the acquiring bank. A Check, which asks whether to take a payment, names the kind of
	// operation without one, and a Confirm names neither.
	case form.Get("OperationType") != "" && form.Get("GatewayName") == "":
		return ignored(body, "a check is not a payment"), nil
	case form.Get("OperationType") == "" && form.Get("GatewayName") == "":
		return confirm(body, form)
	}
	return paid(body, form)
}

// unreported is why a notification about a payment is none to report, empty when it is one.
func unreported(form url.Values) string {
	switch {
	case form.Get("TestMode") != "0":
		return "a test payment is not reported"
	case form.Get("OperationType") != "" && form.Get("OperationType") != "Payment":
		return "money paid out is not a payment"
	case strings.TrimSpace(form.Get("Email")) == "":
		return "the payment has no email address"
	}
	return ""
}

// paid reads a Pay. An authorization is money held, not received: its Confirm reports it.
func paid(body []byte, form url.Values) (*v1.VerifyCallbackResponse, error) {
	if form.Get("Status") != "Completed" {
		return ignored(body, "the money is not received yet"), nil
	}
	if reason := unreported(form); reason != "" {
		return ignored(body, reason), nil
	}
	total, ok := money(form.Get("Amount"))
	at, err := time.Parse(timeLayout, form.Get("DateTime"))
	if !ok || err != nil || !currencyCode.MatchString(form.Get("Currency")) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	made := at.UTC().Format(time.RFC3339Nano)
	order := &v1.Order{
		ExternalId: form.Get("TransactionId"), OccurredAt: made, UpdatedAt: made,
		Currency: form.Get("Currency"), Total: total, Email: strings.TrimSpace(form.Get("Email")),
	}
	return accepted(&v1.BusinessEvents{
		DeliveryId: "paid:" + order.ExternalId,
		Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}},
	}), nil
}

// confirm names a two-stage payment. A Confirm carries the time the payment was made, not the one it
// was confirmed at, so the payment is read when the reference is resolved.
func confirm(body []byte, form url.Values) (*v1.VerifyCallbackResponse, error) {
	if form.Get("Status") != "Completed" {
		return ignored(body, "the money is not received yet"), nil
	}
	if reason := unreported(form); reason != "" {
		return ignored(body, reason), nil
	}
	id := form.Get("TransactionId")
	at, err := time.Parse(timeLayout, form.Get("DateTime"))
	if err != nil {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// The delivery id is that of a Pay: both report the one order.
	return referred(confirmed, id, billing.Facts{ID: "paid:" + id, At: at.UTC(), Email: strings.TrimSpace(form.Get("Email"))})
}

func failed(body []byte, form url.Values) (*v1.VerifyCallbackResponse, error) {
	if reason := unreported(form); reason != "" {
		return ignored(body, reason), nil
	}
	total, ok := money(form.Get("Amount"))
	at, err := time.Parse(timeLayout, form.Get("DateTime"))
	if !ok || err != nil || !currencyCode.MatchString(form.Get("Currency")) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	id := form.Get("TransactionId")
	properties := map[string]any{
		"currency": form.Get("Currency"), "invoiceId": id, "total": json.Number(total), "amountDue": json.Number(total),
	}
	maps.Copy(properties, lo.OmitByValues(map[string]any{
		"invoiceNumber": form.Get("InvoiceId"), "subscriptionId": form.Get("SubscriptionId"),
	}, []any{""}))
	return referred(billing.Failed, id, billing.Facts{
		ID: billing.Failed + ":" + id, At: at.UTC(), Email: strings.TrimSpace(form.Get("Email")), Properties: properties,
	})
}

// refund names the payment a refund is of. Both are read when the reference is resolved: a refund can
// still be declined, and neither the currency nor the total of its payment comes with it.
func refund(body []byte, form url.Values) (*v1.VerifyCallbackResponse, error) {
	if kind := form.Get("OperationType"); kind != "" && kind != "Refund" {
		return ignored(body, "money paid out is not a refund"), nil
	}
	status := form.Get("Status")
	if status != "" && status != "Completed" {
		return ignored(body, "the refund is not completed"), nil
	}
	id, payment := form.Get("TransactionId"), form.Get("PaymentTransactionId")
	total, ok := money(form.Get("Amount"))
	at, err := time.Parse(timeLayout, form.Get("DateTime"))
	if !ok || err != nil || !transactionID.MatchString(payment) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// A notification that names the status is another delivery than one that did not.
	delivery := refunded + ":" + id
	if status != "" {
		delivery += ":" + status
	}
	return referred(refunded, payment, billing.Facts{
		ID: delivery, At: at.UTC(), Email: strings.TrimSpace(form.Get("Email")), Read: map[string]string{
			"refund": id, "amount": total, "status": status, "method": form.Get("PaymentMethod"),
		},
	})
}

// recurrent reads a change of a subscription's status. It carries no time, so it is of when it arrived,
// and no sign of test mode.
func recurrent(body []byte, form url.Values) (*v1.VerifyCallbackResponse, error) {
	id, status := form.Get("Id"), form.Get("Status")
	successful, err := strconv.Atoi(form.Get("SuccessfulTransactionsNumber"))
	if err != nil {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// A PastDue one is left out: its plan has not changed, and each failed charge is told by Fail.
	var kind, state string
	switch status {
	case "Active":
		// An Active one past its first payment is a renewal, which is no new subscription. The id keeps
		// a new one from being started twice.
		if successful > 1 {
			return ignored(body, "the subscription goes on"), nil
		}
		kind, state = billing.Started, "active"
	case "Cancelled", "Rejected", "Expired":
		kind, state = billing.Canceled, "canceled"
	default:
		return ignored(body, "the subscription's status is not one that is reported"), nil
	}
	email := strings.TrimSpace(form.Get("Email"))
	if email == "" {
		return ignored(body, "the subscription has no email address"), nil
	}
	properties := map[string]any{"subscriptionId": id, "status": state}
	if kind == billing.Canceled {
		properties["cancellationReason"] = status
	}
	if currencyCode.MatchString(form.Get("Currency")) {
		properties["currency"] = form.Get("Currency")
		if amount, ok := money(form.Get("Amount")); ok {
			properties["unitAmount"] = json.Number(amount)
		}
	}
	if interval := form.Get("Interval"); interval != "" {
		properties["interval"] = strings.ToLower(interval)
	}
	if period, err := strconv.Atoi(form.Get("Period")); err == nil && period > 1 {
		properties["intervalCount"] = period
	}
	if next, err := time.Parse(timeLayout, form.Get("NextTransactionDate")); err == nil && kind != billing.Canceled {
		properties["currentPeriodEndsAt"] = next.UTC().Format(time.RFC3339)
	}
	return referred(kind, id, billing.Facts{ID: kind + ":" + id, At: time.Now().UTC(), Email: email, Properties: properties})
}

func resolved(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: items},
	}}
}

// ResolveNotification records what a reference carries, and for a confirmed payment or a refund reads
// what it names.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	if reference.GetKind() != refunded && reference.GetKind() != confirmed {
		action, facts, ok := billing.Open(reference)
		if !ok || facts.Email == "" {
			return nil, errResponse
		}
		return billing.Record(billing.Fact{ID: facts.ID, At: facts.At, Action: action, Email: facts.Email, Properties: facts.Properties})
	}
	var facts billing.Facts
	if json.Unmarshal(reference.GetFacts(), &facts) != nil || !transactionID.MatchString(reference.GetId()) ||
		reference.GetKind() == refunded && !transactionID.MatchString(facts.Read["refund"]) {
		return nil, errResponse
	}
	s, ok := siteOf(req.GetAccount().GetCredentials().GetValues())
	// The credentials must be of the connected site.
	if !ok || s.publicID != req.GetAccount().GetId() {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var back transaction
	unfound := false
	if reference.GetKind() == refunded {
		var response *v1.ResolveNotificationResponse
		var err error
		back, response, err = a.settled(ctx, s, facts.Read["refund"])
		unfound = response.GetIgnored() == v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		if err != nil || response != nil && !unfound {
			return response, err
		}
	}
	original, response, err := a.settled(ctx, s, reference.GetId())
	// A refund is never dropped because CloudPayments does not find its payment.
	if reference.GetKind() == refunded && response.GetIgnored() == v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
		return unfinished(), nil
	}
	if response != nil || err != nil {
		return response, err
	}
	original.Email = cmp.Or(strings.TrimSpace(original.Email), facts.Email)
	if !original.payment() {
		return billing.Ignore("the operation is not a payment that was counted"), nil
	}
	if original.Email == "" {
		return billing.Ignore("the payment has no email address"), nil
	}
	order, reason := original.order()
	if reason != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
		return billing.Ignore("the payment cannot be recorded"), nil
	}
	if reference.GetKind() == refunded {
		total, positive := money(back.Amount.String())
		at, ok := back.occurred()
		if unfound {
			// The signed notification stands for the refund. One made by SBP can still be declined, so it
			// is taken only when it says it is completed, or was not made by SBP. The documented refund
			// notification names no method; a payment made by card was not made by SBP.
			method := facts.Read["method"]
			card := method == "" && original.CardLastFour != "" || method != "" && !strings.EqualFold(method, "Sbp")
			if facts.Read["status"] != "Completed" && !card {
				return unfinished(), nil
			}
			total, positive = money(facts.Read["amount"])
			at, ok = facts.At, true
		}
		if !positive || !ok {
			return billing.Ignore("the refund cannot be recorded"), nil
		}
		order.UpdatedAt = at.Format(time.RFC3339Nano)
		order.Refunds = []*v1.OrderRefund{{ExternalId: facts.Read["refund"], OccurredAt: order.UpdatedAt, Total: total}}
	}
	return resolved(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}}), nil
}

// settled reads an operation that was told to be completed, or returns the answer that stands for it:
// it is asked again while the operation is not final.
func (a *Adapter) settled(ctx context.Context, s site, id string) (transaction, *v1.ResolveNotificationResponse, error) {
	out, issue, found, err := a.transaction(ctx, s, id)
	switch {
	case err != nil || issue != nil:
		return out, &v1.ResolveNotificationResponse{Issue: issue}, err
	case !found:
		return out, &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	case out.Status == "Declined" || out.Status == "Cancelled":
		return out, billing.Ignore("the operation was declined"), nil
	case out.Status != "Completed":
		return out, unfinished(), nil
	// A refund need not say whether it is a test; payment() holds a payment to saying it is not.
	case out.Test != nil && *out.Test || out.Type != nil && *out.Type == payoutType:
		return out, billing.Ignore("a test or a payout is not reported"), nil
	}
	return out, nil, nil
}

// unfinished asks for the reference to be resolved again.
func unfinished() *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
}
