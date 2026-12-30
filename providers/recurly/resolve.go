package recurly

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/internal/exchange"
)

const (
	stateActive   = "active"
	stateCanceled = "canceled"
	stateExpired  = "expired"
	statePaused   = "paused"
)

type subscription struct {
	ID      string
	State   string
	Account person
	Plan    struct {
		ID   string
		Code string
		Name string
	}
	Currency         string
	UnitAmount       json.Number `json:"unit_amount"`
	Quantity         int64
	TrialEndsAt      string `json:"trial_ends_at"`
	PeriodEndsAt     string `json:"current_period_ends_at"`
	ExpiresAt        string `json:"expires_at"`
	ExpirationReason string `json:"expiration_reason"`
}

type invoice struct {
	ID            string
	Number        string
	Type          string
	State         string
	Origin        string
	Account       person
	Currency      string
	Total         json.Number
	Paid          json.Number
	Balance       json.Number
	Subscriptions []string `json:"subscription_ids"`
}

type transaction struct {
	Type     string
	Account  person
	Currency string
	Amount   json.Number
	Invoice  *struct {
		ID     string
		Number string
	}
	Subscriptions []string `json:"subscription_ids"`
}

// found is what a read says of the fact: whom it is about and its properties, or why there is none
// to report.
type found struct {
	person     person
	properties map[string]any
	ignored    string
}

// ResolveNotification reads the object the webhook named. What it says is what the object holds when
// read.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	action, facts, ok := billing.Open(req.GetReference())
	object := req.GetReference().GetId()
	if !ok || !identifier.MatchString(object) {
		return nil, errResponse
	}
	s, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var (
		result found
		answer exchange.Answer
		err    error
	)
	switch facts.Read["type"] {
	case subscriptionObject:
		var read subscription
		if answer, err = a.get(ctx, s, "/subscriptions/uuid-"+object, &read); answer.Issue == nil && err == nil {
			result = read.fact(req.GetReference().GetKind(), facts.At)
		}
	case invoiceObject:
		var read invoice
		if answer, err = a.get(ctx, s, "/invoices/number-"+object, &read); answer.Issue == nil && err == nil {
			result = read.paid()
		}
	case paymentObject:
		var read transaction
		if answer, err = a.get(ctx, s, "/transactions/uuid-"+object, &read); answer.Issue == nil && err == nil {
			result, answer, err = a.failed(ctx, s, read)
		}
	default:
		return nil, errResponse
	}
	switch {
	case err != nil:
		return nil, err
	case answer.Status == http.StatusNotFound:
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	case answer.Issue != nil:
		return &v1.ResolveNotificationResponse{Issue: answer.Issue}, nil
	case result.ignored != "":
		return billing.Ignore(result.ignored), nil
	case result.person.Email == "":
		return billing.Ignore("the account has no email address"), nil
	}
	name := result.person.FirstName
	if last := result.person.LastName; last != "" {
		if name != "" {
			name += " "
		}
		name += last
	}
	return billing.Record(billing.Fact{
		ID: facts.ID, At: facts.At, Action: action, Email: result.person.Email, Name: name, Properties: result.properties,
		AsOf: time.Now(),
	})
}

// positive reports whether the sum is more than nothing.
func positive(sum json.Number) bool {
	value, err := sum.Float64()
	return err == nil && value > 0
}

// fact is what the subscription, as read, says of an event of the kind that happened at the time.
func (s subscription) fact(kind string, at time.Time) found {
	trialEnd, _ := time.Parse(time.RFC3339, s.TrialEndsAt)
	trial := trialEnd.After(at)
	switch {
	case kind == billing.Started && s.State != stateActive && s.State != stateCanceled && s.State != stateExpired:
		return found{ignored: "the subscription has not started"}
	case kind == billing.Changed && s.State == stateExpired:
		return found{ignored: "the subscription is over"}
	case kind == billing.TrialEnding && (!trial || s.State != stateActive):
		return found{ignored: "no trial is about to end"}
	}
	// A canceled subscription is one that will not renew: it runs until it expires.
	var status string
	switch s.State {
	case stateActive, stateCanceled:
		status = "active"
		if trial {
			status = "trialing"
		}
	case stateExpired:
		status = "canceled"
	case statePaused:
		status = "paused"
	}
	properties := map[string]any{"subscriptionId": s.ID}
	for name, value := range map[string]string{
		"currency": s.Currency, "status": status, "priceId": s.Plan.Code, "productId": s.Plan.ID, "plan": s.Plan.Name,
		"trialEndsAt": s.TrialEndsAt, "currentPeriodEndsAt": s.PeriodEndsAt, "cancellationReason": s.ExpirationReason,
	} {
		if value != "" {
			properties[name] = value
		}
	}
	if s.State == stateCanceled && s.ExpiresAt != "" {
		properties["cancelsAt"] = s.ExpiresAt
	}
	if s.Quantity > 0 {
		properties["quantity"] = s.Quantity
	}
	if s.UnitAmount != "" {
		properties["unitAmount"] = s.UnitAmount
	}
	return found{person: s.Account, properties: properties}
}

// billingReasons are the origins of an invoice that the billing sources have a word for.
var billingReasons = map[string]string{"renewal": "subscription_cycle", "immediate_change": "subscription_update"}

func invoiceProperties(currency, id, number string, subscriptions []string) map[string]any {
	properties := map[string]any{"currency": currency, "invoiceId": id, "invoiceNumber": number}
	if len(subscriptions) > 0 {
		properties["subscriptionId"] = subscriptions[0]
	}
	return properties
}

// paid is what a closed invoice says: it closes too when its collection fails.
func (i invoice) paid() found {
	if i.Type == "credit" || i.State != "paid" || !positive(i.Total) {
		return found{ignored: "the invoice was not paid"}
	}
	properties := invoiceProperties(i.Currency, i.ID, i.Number, i.Subscriptions)
	properties["total"], properties["amountPaid"] = i.Total, i.Paid
	if reason := billingReasons[i.Origin]; reason != "" {
		properties["billingReason"] = reason
	}
	return found{person: i.Account, properties: properties}
}

// failed is what a failed payment says of the invoice it was to pay.
func (a *Adapter) failed(ctx context.Context, s account, t transaction) (found, exchange.Answer, error) {
	if t.Invoice == nil || t.Type == "verify" || t.Type == "refund" || !positive(t.Amount) {
		return found{ignored: "the payment was for no invoice"}, exchange.Answer{}, nil
	}
	if !identifier.MatchString(t.Invoice.ID) {
		return found{}, exchange.Answer{}, errResponse
	}
	properties := invoiceProperties(t.Currency, t.Invoice.ID, t.Invoice.Number, t.Subscriptions)
	properties["amountDue"] = t.Amount
	var read invoice
	answer, err := a.get(ctx, s, "/invoices/"+t.Invoice.ID, &read)
	if err != nil || (answer.Status != http.StatusNotFound && answer.Issue != nil) {
		return found{}, answer, err
	}
	if read.Total != "" {
		properties["total"] = read.Total
	}
	if reason := billingReasons[read.Origin]; reason != "" {
		properties["billingReason"] = reason
	}
	return found{person: t.Account, properties: properties}, exchange.Answer{}, nil
}
