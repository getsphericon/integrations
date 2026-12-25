package paddle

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
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	signatureHeader    = "Paddle-Signature"
	signatureTolerance = 5 * time.Minute

	createdEvent   = "subscription.created"
	updatedEvent   = "subscription.updated"
	canceledEvent  = "subscription.canceled"
	completedEvent = "transaction.completed"
	failedEvent    = "transaction.payment_failed"

	cancelAction = "cancel"
	// historyBefore and historyAfter are the span around an update whose entries are read.
	historyBefore = time.Minute
	historyAfter  = 5 * time.Second
	// clockTolerance is how much later than its update the update's own entry may be dated.
	clockTolerance = time.Second
	// historyLag is how old an update may be and still be read again for its entry. It must stay under
	// a caller's few minutes of retries, or the delivery fails before it is ever settled.
	historyLag = 5 * time.Minute

	historyPermission     = "subscription_history.read"
	destinationPermission = "notification_setting.write"
)

// eventTypes are the events VerifyCallback reads.
var eventTypes = []string{createdEvent, updatedEvent, canceledEvent, completedEvent, failedEvent}

var signature = webhookhmac.Combined{
	SignatureHeader: signatureHeader, PairSeparator: ";", TimestampKey: "ts", SignatureKey: "h1", Delimiter: ":",
	Tolerance: signatureTolerance,
}

type period struct {
	EndsAt string `json:"ends_at"`
}

type money struct {
	Amount   string
	Currency string `json:"currency_code"`
}

type cycle struct{ Interval string }

type item struct {
	Quantity  int64
	Recurring bool
	Trial     *period `json:"trial_dates"`
	Price     struct {
		ID           string
		UnitPrice    money  `json:"unit_price"`
		BillingCycle *cycle `json:"billing_cycle"`
	}
	Product struct{ ID, Name string }
}

type scheduledChange struct {
	Action      string
	EffectiveAt string `json:"effective_at"`
}

type subscription struct {
	ID        string
	Status    string
	Customer  string           `json:"customer_id"`
	Currency  string           `json:"currency_code"`
	Period    *period          `json:"current_billing_period"`
	Scheduled *scheduledChange `json:"scheduled_change"`
	Items     []item
}

type transaction struct {
	ID            string
	Customer      string `json:"customer_id"`
	Subscription  string `json:"subscription_id"`
	Currency      string `json:"currency_code"`
	Origin        string
	InvoiceNumber string `json:"invoice_number"`
	Details       struct {
		Totals struct {
			Total      string
			GrandTotal string `json:"grand_total"`
		}
	}
	Payments []struct{ Status string }
}

type event struct {
	ID         string `json:"event_id"`
	Type       string `json:"event_type"`
	OccurredAt string `json:"occurred_at"`
	Data       json.RawMessage
}

// VerifyCallback reads a notification. It names the customer by id alone, so the person is read when
// the reference is resolved.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Now()) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivered event
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivered) != nil {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if !slices.Contains(eventTypes, delivered.Type) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	at, err := time.Parse(time.RFC3339Nano, delivered.OccurredAt)
	if err != nil || delivered.ID == "" {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind, object, facts, ok := delivered.read()
	if !ok {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// Without a customer it names no one person.
	if kind == "" || facts.Read["customer"] == "" {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	facts.At = at.UTC()
	return billing.Verified(kind, object, facts)
}

// read is the kind of the reference the event makes, empty when it says nothing to report, the object
// it is about and what it says of it. An update is taken for a change until its history is read. ok
// is false for data that cannot be read.
func (e event) read() (kind, object string, facts billing.Facts, ok bool) {
	if strings.HasPrefix(e.Type, "transaction.") {
		var data transaction
		if json.Unmarshal(e.Data, &data) != nil || data.ID == "" || data.Currency == "" {
			return "", "", facts, false
		}
		return e.payment(data)
	}
	var data subscription
	if json.Unmarshal(e.Data, &data) != nil || data.ID == "" || data.Status == "" {
		return "", "", facts, false
	}
	facts.ID, facts.Read = e.ID, map[string]string{"customer": data.Customer}
	facts.Properties = data.properties()
	switch e.Type {
	case createdEvent:
		if data.Status == "active" || data.Status == "trialing" {
			kind, facts.ID = billing.Started, billing.Started+":"+data.ID
		}
	case canceledEvent:
		kind, facts.ID = billing.Canceled, billing.Canceled+":"+data.ID
	case updatedEvent:
		if data.Status != "canceled" {
			kind = billing.Changed
			facts.Read["history"] = data.ID
			if change := data.Scheduled; change != nil && change.Action == cancelAction {
				facts.Read["cancelsAt"] = change.EffectiveAt
			}
		}
	}
	return kind, data.ID, facts, true
}

func (e event) payment(data transaction) (kind, object string, facts billing.Facts, ok bool) {
	total, totalOK := amount(data.Details.Totals.Total, data.Currency)
	due, dueOK := amount(data.Details.Totals.GrandTotal, data.Currency)
	if !totalOK || !dueOK {
		return "", "", facts, false
	}
	properties := map[string]any{"currency": data.Currency, "invoiceId": data.ID, "total": total}
	for name, value := range map[string]string{
		"invoiceNumber": data.InvoiceNumber, "subscriptionId": data.Subscription, "billingReason": billingReasons[data.Origin],
	} {
		if value != "" {
			properties[name] = value
		}
	}
	facts.Read, facts.Properties = map[string]string{"customer": data.Customer}, properties
	// A transaction of nothing, such as the one that opens a free trial, is no payment. One paid wholly
	// by credit is: its grand total is zero and its total is not.
	if strings.Trim(data.Details.Totals.Total, "0") == "" {
		return "", data.ID, facts, true
	}
	if e.Type == completedEvent {
		properties["amountPaid"] = due
		facts.ID = billing.Paid + ":" + data.ID
		return billing.Paid, data.ID, facts, true
	}
	properties["amountDue"] = due
	attempts := 0
	for _, attempt := range data.Payments {
		if attempt.Status == "error" {
			attempts++
		}
	}
	if attempts > 0 {
		properties["attemptCount"] = attempts
	}
	facts.ID = e.ID
	return billing.Failed, data.ID, facts, true
}

// billingReasons are the origins of a transaction that the billing sources have a word for.
var billingReasons = map[string]string{"subscription_recurring": "subscription_cycle", "subscription_update": "subscription_update"}

// properties are what the event says of the subscription. The first recurring item stands for the
// plan.
func (s subscription) properties() map[string]any {
	properties := map[string]any{"subscriptionId": s.ID, "status": s.Status}
	set := func(name, value string) {
		if value != "" {
			properties[name] = value
		}
	}
	set("currency", s.Currency)
	if s.Period != nil {
		set("currentPeriodEndsAt", s.Period.EndsAt)
	}
	if s.Scheduled != nil && s.Scheduled.Action == cancelAction {
		set("cancelsAt", s.Scheduled.EffectiveAt)
	}
	index := slices.IndexFunc(s.Items, func(i item) bool { return i.Recurring })
	if index < 0 {
		return properties
	}
	first := s.Items[index]
	set("priceId", first.Price.ID)
	set("productId", first.Product.ID)
	set("plan", first.Product.Name)
	if first.Price.BillingCycle != nil {
		set("interval", first.Price.BillingCycle.Interval)
	}
	if s.Status == "trialing" && first.Trial != nil {
		set("trialEndsAt", first.Trial.EndsAt)
	}
	if first.Quantity > 0 {
		properties["quantity"] = first.Quantity
	}
	// A price states its amount in its base currency, which need not be the subscription's.
	if first.Price.UnitPrice.Currency == s.Currency {
		if value, ok := amount(first.Price.UnitPrice.Amount, s.Currency); ok {
			properties["unitAmount"] = value
		}
	}
	return properties
}

// amount is a sum in the currency's main unit, from Paddle's count of its lowest denomination.
func amount(minor, currency string) (json.Number, bool) {
	count, err := strconv.ParseInt(minor, 10, 64)
	if err != nil {
		return "", false
	}
	digits := 2
	switch currency {
	case "CLP", "JPY", "KRW", "VND":
		digits = 0
	}
	return billing.Decimal(count, digits), true
}

// ResolveNotification reads the customer's email and name and, for an update, what changed.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	action, facts, ok := billing.Open(req.GetReference())
	if !ok || facts.Read["customer"] == "" {
		return nil, errResponse
	}
	key := req.GetCredentials()[keySetting]
	if facts.Read["history"] != "" {
		kind, id, issue, err := a.updated(ctx, key, facts)
		switch {
		case err != nil:
			return nil, err
		case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
			return &v1.ResolveNotificationResponse{Issue: issue}, nil
		case kind == "":
			return billing.Ignore("the update changed no plan and no cancellation"), nil
		}
		action, _ = billing.Action(kind)
		facts.ID = id
	}
	var found struct{ Data customer }
	status, err := a.get(ctx, key, "/customers/"+url.PathEscape(facts.Read["customer"]), &found)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound:
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	case status != http.StatusOK:
		return &v1.ResolveNotificationResponse{Issue: billing.StatusIssue(status)}, nil
	case found.Data.Email == "":
		return billing.Ignore("the customer has no email address"), nil
	}
	return billing.Record(billing.Fact{
		ID: facts.ID, At: facts.At, Action: action, Email: found.Data.Email, Name: found.Data.Name, Properties: facts.Properties,
	})
}

type historyEntry struct {
	Group  string `json:"group_id"`
	At     string `json:"occurred_at"`
	Detail struct {
		Action    string
		From      string           `json:"effective_from"`
		Scheduled *scheduledChange `json:"scheduled_change"`
	}
}

// updated says what an update is. A notification carries no earlier values and Paddle sends one for
// every renewal too, so the subscription's history tells a change from the rest, each named by the
// request that made it.
//
// The update's own entry is the newest reported one no later than the update: a later one belongs to
// a later update. The history may trail the notification, so while no entry at all is dated near the
// update, its own is taken to be still missing.
func (a *Adapter) updated(ctx context.Context, key string, facts billing.Facts) (kind, id string, issue v1.CheckIssue, err error) {
	query := url.Values{
		"occurred_at[GTE]": {facts.At.Add(-historyBefore).Format(time.RFC3339)},
		"occurred_at[LTE]": {facts.At.Add(historyAfter).Format(time.RFC3339)},
		"per_page":         {"50"},
	}
	var page struct{ Data []historyEntry }
	status, err := a.get(ctx, key, "/subscriptions/"+url.PathEscape(facts.Read["history"])+"/history?"+query.Encode(), &page)
	if err != nil {
		return "", "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return "", "", billing.StatusIssue(status), nil
	}
	written := false
	// Listed newest first.
	for _, entry := range page.Data {
		at, err := time.Parse(time.RFC3339Nano, entry.At)
		if err != nil {
			return "", "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, errResponse
		}
		written = written || facts.At.Sub(at).Abs() <= historyAfter
		if is := entry.kind(facts.Read["cancelsAt"] != ""); kind == "" && is != "" && !at.After(facts.At.Add(clockTolerance)) {
			kind, id = is, is+":"+entry.Group
		}
	}
	if !written && time.Since(facts.At) < historyLag {
		return "", "", v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return kind, id, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// kind is what the entry reports, empty when nothing. leaving says whether the update shows a
// cancellation scheduled.
func (e historyEntry) kind(leaving bool) string {
	cancel := e.Detail.Scheduled != nil && e.Detail.Scheduled.Action == cancelAction
	switch e.Detail.Action {
	case "subscription_item_added", "subscription_item_removed", "subscription_item_quantity_updated":
		return billing.Changed
	case "subscription_scheduled_change_added", "subscription_scheduled_change_updated":
		if cancel && leaving {
			return billing.Cancellation
		}
	// A cancellation at the period's end is also written as one of the subscription itself. Entries of
	// one request share their group, so both give one id.
	case "subscription_canceled":
		if e.Detail.From == "next_billing_period" && leaving {
			return billing.Cancellation
		}
	case "subscription_scheduled_change_removed":
		if cancel {
			return billing.Changed
		}
	}
	return ""
}
