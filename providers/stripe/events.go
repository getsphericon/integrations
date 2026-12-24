package stripe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	signatureHeader = "Stripe-Signature"
	// signatureTolerance is the one Stripe's libraries use.
	signatureTolerance = 5 * time.Minute
	// maxReferenceID is the longest reference the executor keeps.
	maxReferenceID = 512
)

// The kinds of a reference, each with the action it is recorded as.
var actions = map[string]string{
	"started":      "Subscription Started",
	"changed":      "Subscription Changed",
	"cancellation": "Subscription Cancellation Scheduled",
	"canceled":     "Subscription Canceled",
	"trial_ending": "Trial End Approached",
	"paid":         "Invoice Paid",
	"failed":       "Payment Failed",
}

// facts are what an event says, kept in the reference: a read made later would see the objects as
// they have become. Amounts are in the currency's minor unit, times in Unix seconds.
type facts struct {
	// ID is what tells the fact from another: the delivery's and the message's id.
	ID       string `json:"e"`
	At       int64  `json:"t"`
	Live     bool   `json:"l,omitempty"`
	Customer string `json:"c"`
	Currency string `json:"u,omitempty"`

	Subscription string `json:"s,omitempty"`
	Status       string `json:"st,omitempty"`
	Price        string `json:"p,omitempty"`
	Product      string `json:"d,omitempty"`
	Quantity     int64  `json:"q,omitempty"`
	UnitAmount   *int64 `json:"a,omitempty"`
	Interval     string `json:"i,omitempty"`
	TrialEnd     int64  `json:"te,omitempty"`
	PeriodEnd    int64  `json:"pe,omitempty"`
	CancelAt     int64  `json:"ca,omitempty"`
	Reason       string `json:"r,omitempty"`
	Feedback     string `json:"f,omitempty"`

	Invoice       string `json:"in,omitempty"`
	Number        string `json:"n,omitempty"`
	Total         int64  `json:"to,omitempty"`
	Paid          int64  `json:"ap,omitempty"`
	Due           int64  `json:"ad,omitempty"`
	BillingReason string `json:"br,omitempty"`
	Attempts      int64  `json:"ac,omitempty"`
	NextAttempt   int64  `json:"na,omitempty"`
}

type event struct {
	ID      string
	Object  string
	Type    string
	Created int64
	// Account is set on the events of a connected account, which are another business's.
	Account  string
	Livemode bool
	Data     struct {
		Object   json.RawMessage
		Previous map[string]json.RawMessage `json:"previous_attributes"`
	}
}

type item struct {
	Quantity         int64
	CurrentPeriodEnd int64 `json:"current_period_end"`
	Price            struct {
		ID         string
		Product    string
		Currency   string
		UnitAmount *int64 `json:"unit_amount"`
		Recurring  *struct{ Interval string }
	}
}

type items struct{ Data []item }

type subscription struct {
	ID                string
	Customer          string
	Status            string
	Currency          string
	Items             items
	TrialEnd          int64 `json:"trial_end"`
	CancelAt          int64 `json:"cancel_at"`
	CancelAtPeriodEnd bool  `json:"cancel_at_period_end"`
	Cancellation      struct {
		Reason   string
		Feedback string
	} `json:"cancellation_details"`
}

type invoice struct {
	ID            string
	Customer      string
	Currency      string
	Number        string
	Total         int64
	AmountPaid    int64  `json:"amount_paid"`
	AmountDue     int64  `json:"amount_due"`
	BillingReason string `json:"billing_reason"`
	AttemptCount  int64  `json:"attempt_count"`
	NextAttempt   int64  `json:"next_payment_attempt"`
	Parent        struct {
		Subscription struct {
			Subscription string
		} `json:"subscription_details"`
	}
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !authentic(req, time.Now()) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivered event
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivered) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// A thin event, another type and a connected account's event are nothing to act on.
	if delivered.Object != "event" || delivered.Account != "" || !handled(delivered.Type) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if delivered.ID == "" || delivered.Created <= 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind, found, ok := delivered.read()
	if !ok {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// Without a customer id it names no one person: a customer kept as an Accounts v2 object has none.
	if kind == "" || found.Customer == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	found.ID, found.At, found.Live = identity(kind, found, delivered.ID), delivered.Created, delivered.Livemode
	encoded, err := json.Marshal(found)
	if err == nil && len(encoded) > maxReferenceID {
		// Ids a business chose itself can be long. The plan is the part an event can do without.
		found.Price, found.Product = "", ""
		encoded, err = json.Marshal(found)
	}
	if err != nil || len(encoded) > maxReferenceID {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: kind, Id: string(encoded), DeliveryId: found.ID}},
		}},
	}, nil
}

// identity names a fact that happens once by its object, since Stripe can make two events of one
// occurrence. A trial can be extended, and then ends anew. The facts one object can repeat are named
// by the event, whose id Stripe keeps when it delivers it again.
func identity(kind string, found facts, eventID string) string {
	switch kind {
	case "paid":
		return kind + ":" + found.Invoice
	case "started", "canceled":
		return kind + ":" + found.Subscription
	case "trial_ending":
		return kind + ":" + found.Subscription + ":" + strconv.FormatInt(found.TrialEnd, 10)
	default:
		return eventID
	}
}

func outcome(result v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: result}
}

// authentic checks the header "t=<seconds>,v1=<hex>,…". It holds a signature for each secret while
// one is rolled, and schemes other than v1 are ignored.
func authentic(req *v1.VerifyCallbackRequest, now time.Time) bool {
	var header []byte
	for _, candidate := range req.GetHeaders() {
		if !strings.EqualFold(candidate.GetName(), signatureHeader) {
			continue
		}
		if header != nil || len(candidate.GetValues()) != 1 {
			return false
		}
		header = candidate.GetValues()[0]
	}
	var timestamp string
	var signatures []string
	for part := range strings.SplitSeq(string(header), ",") {
		switch name, value, _ := strings.Cut(part, "="); name {
		case "t":
			timestamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	// The signed material is the time, a dot and the body, and one digest of it is matched against
	// every signature.
	scheme := webhookhmac.Scheme{
		Input: webhookhmac.TimestampAndBody, TimestampHeader: "t", SignatureHeader: "v1", List: true, Tolerance: signatureTolerance,
	}
	return scheme.Verify(&v1.VerifyCallbackRequest{Body: req.GetBody(), Headers: []*v1.CallbackHeader{
		{Name: "t", Values: [][]byte{[]byte(timestamp)}}, {Name: "v1", Values: [][]byte{[]byte(strings.Join(signatures, " "))}},
	}}, req.GetSettings()[secretSetting], now)
}

func handled(eventType string) bool {
	switch eventType {
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted",
		"customer.subscription.trial_will_end", "invoice.paid", "invoice.payment_failed":
		return true
	}
	return false
}

// read is the kind of the reference the event makes, empty when it says nothing to report, and its
// facts. ok is false for an object that cannot be read.
func (e event) read() (kind string, found facts, ok bool) {
	if strings.HasPrefix(e.Type, "invoice.") {
		var object invoice
		if json.Unmarshal(e.Data.Object, &object) != nil || object.ID == "" || object.Currency == "" {
			return "", facts{}, false
		}
		found = facts{
			Customer: object.Customer, Currency: object.Currency, Invoice: object.ID, Number: object.Number, Total: object.Total,
			BillingReason: object.BillingReason, Subscription: object.Parent.Subscription.Subscription,
		}
		// An invoice that asks for nothing, such as the one that opens a free trial, is no payment.
		switch {
		case e.Type == "invoice.paid" && object.Total > 0:
			found.Paid = object.AmountPaid
			return "paid", found, true
		case e.Type == "invoice.payment_failed" && object.AmountDue > 0:
			found.Due, found.Attempts, found.NextAttempt = object.AmountDue, object.AttemptCount, object.NextAttempt
			return "failed", found, true
		}
		return "", found, true
	}
	var object subscription
	if json.Unmarshal(e.Data.Object, &object) != nil || object.ID == "" || object.Status == "" {
		return "", facts{}, false
	}
	found = facts{
		Customer: object.Customer, Currency: object.Currency, Subscription: object.ID, Status: object.Status,
		TrialEnd: object.TrialEnd, CancelAt: object.CancelAt, Reason: object.Cancellation.Reason, Feedback: object.Cancellation.Feedback,
	}
	// The first item stands for the plan. Its period is the subscription's since API version 2025-03-31.
	if len(object.Items.Data) != 0 {
		first := object.Items.Data[0]
		found.Price, found.Product, found.Quantity = first.Price.ID, first.Price.Product, first.Quantity
		found.PeriodEnd = first.CurrentPeriodEnd
		// The price states its amount in its default currency, which need not be the subscription's.
		if first.Price.Currency == object.Currency {
			found.UnitAmount = first.Price.UnitAmount
		}
		if first.Price.Recurring != nil {
			found.Interval = first.Price.Recurring.Interval
		}
	}
	running := object.Status == "active" || object.Status == "trialing"
	switch e.Type {
	case "customer.subscription.created":
		// One whose first payment is pending has not started: the update that makes it run says so.
		if running {
			return "started", found, true
		}
	case "customer.subscription.deleted":
		// One that expired unpaid never started.
		if object.Status != "incomplete_expired" {
			return "canceled", found, true
		}
	case "customer.subscription.trial_will_end":
		// Stripe sends it too when a trial is ended at once, and then nothing is about to end.
		if object.Status == "trialing" && object.TrialEnd > e.Created {
			return "trial_ending", found, true
		}
	case "customer.subscription.updated":
		return updated(object, e.Data.Previous), found, true
	}
	return "", found, true
}

// updated is what an update reports. Stripe sends one for every renewal and change of status too,
// which the invoice events and the end of the subscription report already.
func updated(now subscription, previous map[string]json.RawMessage) string {
	// before decodes the earlier value of a changed attribute over its present one.
	before := func(name string, value any) bool {
		raw, changed := previous[name]
		return changed && json.Unmarshal(raw, value) == nil
	}
	var status string
	if before("status", &status) && status == "incomplete" {
		if now.Status == "active" || now.Status == "trialing" {
			return "started"
		}
		return ""
	}
	switch now.Status {
	case "active", "trialing", "past_due", "unpaid", "paused":
	default:
		return ""
	}
	// A null before means no date, and leaves a nil pointer.
	present := now.CancelAt
	atPeriodEnd, cancelAt := now.CancelAtPeriodEnd, &present
	before("cancel_at_period_end", &atPeriodEnd)
	before("cancel_at", &cancelAt)
	leaving := now.CancelAtPeriodEnd || now.CancelAt != 0
	left := atPeriodEnd || (cancelAt != nil && *cancelAt != 0)
	switch {
	case leaving && !left:
		return "cancellation"
	case left && !leaving:
		return "changed"
	}
	var old items
	if before("items", &old) {
		if was, is := plans(old), plans(now.Items); was != nil && is != nil && !slices.Equal(was, is) {
			return "changed"
		}
	}
	return ""
}

// plans are the prices and quantities of the items, nil when one cannot be read: a renewal changes
// the items' period alone.
func plans(list items) []string {
	var out []string
	for _, entry := range list.Data {
		if entry.Price.ID == "" {
			return nil
		}
		out = append(out, entry.Price.ID+" "+strconv.FormatInt(entry.Quantity, 10))
	}
	slices.Sort(out)
	return out
}

// ResolveNotification reads the person's email and name and the plan's name. The person is named by
// email alone: an id of Stripe's could be taken for an id of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	key := req.GetCredentials()[keySetting]
	action, known := actions[req.GetReference().GetKind()]
	var found facts
	if !known || json.Unmarshal([]byte(req.GetReference().GetId()), &found) != nil || found.Customer == "" || found.ID == "" {
		return nil, errResponse
	}
	if !restricted(key) {
		return &v1.ResolveNotificationResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	// A signing secret of the other mode than the key must not mix test data into a live account.
	if found.Live != strings.HasPrefix(key, liveKeyPrefix) {
		return ignore("the event and the key are of different modes, test and live"), nil
	}
	var person customer
	status, err := a.get(ctx, key, "/v1/customers/"+url.PathEscape(found.Customer), &person)
	if err != nil {
		return nil, err
	}
	// A key without the permission is mended by its owner, so the event waits instead of being dropped.
	switch {
	case status == http.StatusNotFound || (status == http.StatusOK && person.Deleted):
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	case status != http.StatusOK:
		return &v1.ResolveNotificationResponse{Issue: statusIssue(status)}, nil
	case person.Email == "":
		return ignore("the customer has no email address"), nil
	}
	properties := found.properties()
	if found.Product != "" {
		var product struct{ Name string }
		status, err := a.get(ctx, key, "/v1/products/"+url.PathEscape(found.Product), &product)
		if err != nil {
			return nil, err
		}
		if status != http.StatusNotFound {
			if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.ResolveNotificationResponse{Issue: issue}, nil
			}
		}
		if product.Name != "" {
			properties["plan"] = product.Name
		}
	}
	traits := map[string]string{"email": person.Email}
	if person.Name != "" {
		traits["name"] = person.Name
	}
	claim, err := json.Marshal(traits)
	if err != nil {
		return nil, errResponse
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	at := timestamppb.New(time.Unix(found.At, 0))
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: found.ID, OccurredAt: at,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: found.ID, OccurredAt: at,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	), nil
}

func (f facts) properties() map[string]any {
	properties := map[string]any{}
	currency := strings.ToUpper(f.Currency)
	if currency != "" {
		properties["currency"] = currency
	}
	for name, value := range map[string]string{
		"subscriptionId": f.Subscription, "status": f.Status, "priceId": f.Price, "productId": f.Product, "interval": f.Interval,
		"cancellationReason": f.Reason, "cancellationFeedback": f.Feedback,
		"invoiceId": f.Invoice, "invoiceNumber": f.Number, "billingReason": f.BillingReason,
	} {
		if value != "" {
			properties[name] = value
		}
	}
	for name, seconds := range map[string]int64{
		"trialEndsAt": f.TrialEnd, "currentPeriodEndsAt": f.PeriodEnd, "cancelsAt": f.CancelAt, "nextPaymentAttemptAt": f.NextAttempt,
	} {
		if seconds > 0 {
			properties[name] = time.Unix(seconds, 0).UTC().Format(time.RFC3339)
		}
	}
	for name, count := range map[string]int64{"quantity": f.Quantity, "attemptCount": f.Attempts} {
		if count > 0 {
			properties[name] = count
		}
	}
	if f.UnitAmount != nil {
		properties["unitAmount"] = amount(*f.UnitAmount, currency)
	}
	if f.Invoice != "" {
		properties["total"] = amount(f.Total, currency)
		if f.Due > 0 {
			properties["amountDue"] = amount(f.Due, currency)
		} else {
			properties["amountPaid"] = amount(f.Paid, currency)
		}
	}
	return properties
}

// amount is a sum in the currency's main unit, from Stripe's count of minor units. ISK and UGX have
// no minor unit, yet Stripe counts them in hundredths.
func amount(minor int64, currency string) json.Number {
	digits := 2
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "JPY", "KMF", "KRW", "MGA", "PYG", "RWF", "VND", "VUV", "XAF", "XOF", "XPF":
		digits = 0
	case "BHD", "JOD", "KWD", "OMR", "TND":
		digits = 3
	}
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	text := strconv.FormatInt(minor, 10)
	if digits == 0 {
		return json.Number(sign + text)
	}
	text = strings.Repeat("0", max(0, digits+1-len(text))) + text
	return json.Number(sign + text[:len(text)-digits] + "." + text[len(text)-digits:])
}

func ignore(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
