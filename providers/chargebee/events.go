package chargebee

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	statusTrial       = "in_trial"
	statusNonRenewing = "non_renewing"
	statusCancelled   = "cancelled"
)

// digits: Chargebee counts in hundredths whatever its list does not mark as a zero-decimal currency, UGX and
// CLF too, and marks MGA. The others are codes it lists that ISO 4217 has no more
// (https://www.chargebee.com/docs/billing/2.0/site-configuration/supported-currencies).
var digits = billing.Digits{
	"UGX": 2, "CLF": 2, "MGA": 0,
	"ANG": 2, "BGN": 2, "HRK": 2, "MRO": 2, "SLL": 2, "STD": 2, "VEF": 2, "ZWL": 2,
}

// statuses are Chargebee's statuses in the words the billing sources share. A subscription that will
// not renew is active until its term ends, which cancelsAt tells.
var statuses = map[string]string{
	statusTrial: "trialing", "active": "active", statusNonRenewing: "active", "paused": "paused", statusCancelled: "canceled",
}

type subscription struct {
	ID               string
	CurrencyCode     string `json:"currency_code"`
	Status           string
	TrialEnd         int64  `json:"trial_end"`
	CurrentTermEnd   int64  `json:"current_term_end"`
	CancelledAt      int64  `json:"cancelled_at"`
	CancelReason     string `json:"cancel_reason"`
	CancelReasonCode string `json:"cancel_reason_code"`
	Unit             string `json:"billing_period_unit"`
	Items            []struct {
		ItemPrice   string `json:"item_price_id"`
		Type        string `json:"item_type"`
		Quantity    int64
		UnitPrice   *int64 `json:"unit_price"`
		UnitDecimal string `json:"unit_price_in_decimal"`
	} `json:"subscription_items"`
}

type invoice struct {
	ID           string
	Subscription string `json:"subscription_id"`
	Status       string
	CurrencyCode string `json:"currency_code"`
	Total        int64
	AmountPaid   int64             `json:"amount_paid"`
	AmountDue    int64             `json:"amount_due"`
	NextRetry    int64             `json:"next_retry_at"`
	Attempts     []json.RawMessage `json:"dunning_attempts"`
}

type event struct {
	ID         string
	Type       string `json:"event_type"`
	OccurredAt int64  `json:"occurred_at"`
	APIVersion string `json:"api_version"`
	Content    struct {
		Customer     customer
		Subscription *subscription
		Invoice      *invoice
	}
}

// authentic checks the basic authentication the member chose for the webhook.
func authentic(req *v1.VerifyCallbackRequest) bool {
	username, password := req.GetSettings()[usernameSetting], req.GetSettings()[passwordSetting]
	header := http.Header{}
	for _, field := range req.GetHeaders() {
		if strings.EqualFold(field.GetName(), "Authorization") {
			for _, value := range field.GetValues() {
				header.Add("Authorization", string(value))
			}
		}
	}
	if username == "" || password == "" || len(header.Values("Authorization")) != 1 {
		return false
	}
	user, sent, ok := (&http.Request{Header: header}).BasicAuth()
	return ok && subtle.ConstantTimeCompare([]byte(user), []byte(username))&
		subtle.ConstantTimeCompare([]byte(sent), []byte(password)) == 1
}

// VerifyCallback reads an event, which holds the objects as they were. Chargebee signs nothing and
// states no time of sending, so the basic authentication is all there is to check.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !authentic(req) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivered event
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivered) != nil ||
		delivered.ID == "" || delivered.Type == "" || delivered.OccurredAt <= 0 {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// The shapes read here are those of API version 2.
	if delivered.APIVersion != "v2" {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	kind, object, facts := delivered.read()
	if kind == "" {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	person := delivered.Content.Customer
	facts.At = time.Unix(delivered.OccurredAt, 0).UTC()
	facts.Email, facts.Phone = person.Email, phonenumber.Pick(person.Phone)
	facts.Name = strings.TrimSpace(person.FirstName + " " + person.LastName)
	return billing.Verified(kind, object, facts)
}

// read is the kind of the reference the event makes, empty when it says nothing to report, the object
// it is about and what it says of it.
func (e event) read() (kind, object string, facts billing.Facts) {
	if e.Type == "payment_succeeded" || e.Type == "payment_failed" {
		return e.payment()
	}
	s := e.Content.Subscription
	if s == nil || s.ID == "" {
		return "", "", facts
	}
	running := s.Status == statusTrial || s.Status == "active" || s.Status == statusNonRenewing
	// A fact that happens once is identified by its object, and another by its event.
	facts.ID = e.ID
	switch e.Type {
	case "subscription_created", "subscription_created_with_backdating", "subscription_started":
		// One that is to start later says so when it does.
		if !running {
			return "", "", facts
		}
		kind, facts.ID = billing.Started, billing.Started+":"+s.ID
	case "subscription_reactivated", "subscription_reactivated_with_backdating":
		if running {
			kind = billing.Started
		}
	case "subscription_changed", "subscription_changed_with_backdating", "subscription_scheduled_cancellation_removed":
		if running || s.Status == "paused" {
			kind = billing.Changed
		}
	case "subscription_cancellation_scheduled":
		if running {
			kind = billing.Cancellation
		}
	case "subscription_cancelled", "subscription_canceled_with_backdating":
		kind, facts.ID = billing.Canceled, billing.Canceled+":"+s.ID+":"+strconv.FormatInt(s.CancelledAt, 10)
	case "subscription_trial_end_reminder":
		if s.Status == statusTrial && s.TrialEnd > e.OccurredAt {
			kind, facts.ID = billing.TrialEnding, billing.TrialEnding+":"+s.ID+":"+strconv.FormatInt(s.TrialEnd, 10)
		}
	}
	if kind == "" {
		return "", "", facts
	}
	facts.Properties, facts.Read = s.properties()
	return kind, s.ID, facts
}

func (e event) payment() (kind, object string, facts billing.Facts) {
	i := e.Content.Invoice
	if i == nil || i.ID == "" || i.CurrencyCode == "" {
		return "", "", facts
	}
	properties := map[string]any{
		"currency": i.CurrencyCode, "invoiceId": i.ID, "invoiceNumber": i.ID,
	}
	digits.Set(properties, "total", i.Total, i.CurrencyCode)
	if i.Subscription != "" {
		properties["subscriptionId"] = i.Subscription
	}
	facts.Properties = properties
	switch {
	// A payment that leaves the invoice open has not paid it.
	case e.Type == "payment_succeeded" && i.Status == "paid" && i.Total > 0:
		digits.Set(properties, "amountPaid", i.AmountPaid, i.CurrencyCode)
		facts.ID = billing.Paid + ":" + i.ID
		return billing.Paid, i.ID, facts
	case e.Type == "payment_failed" && i.AmountDue > 0:
		digits.Set(properties, "amountDue", i.AmountDue, i.CurrencyCode)
		if len(i.Attempts) > 0 {
			properties["attemptCount"] = len(i.Attempts)
		}
		setTime(properties, "nextPaymentAttemptAt", i.NextRetry)
		facts.ID = e.ID
		return billing.Failed, i.ID, facts
	}
	return "", "", facts
}

// properties are what the event says of the subscription, and the item price of its plan.
func (s *subscription) properties() (map[string]any, map[string]string) {
	properties := map[string]any{"subscriptionId": s.ID}
	set := func(name, value string) {
		if value != "" {
			properties[name] = value
		}
	}
	set("currency", s.CurrencyCode)
	set("status", statuses[s.Status])
	set("interval", s.Unit)
	reason := s.CancelReason
	if reason == "" {
		reason = s.CancelReasonCode
	}
	set("cancellationReason", reason)
	setTime(properties, "trialEndsAt", s.TrialEnd)
	setTime(properties, "currentPeriodEndsAt", s.CurrentTermEnd)
	if s.Status != statusCancelled {
		setTime(properties, "cancelsAt", s.CancelledAt)
	}
	for _, item := range s.Items {
		if item.Type != "plan" || item.ItemPrice == "" {
			continue
		}
		properties["priceId"] = item.ItemPrice
		if item.Quantity > 0 {
			properties["quantity"] = item.Quantity
		}
		// A site with fractional prices states them as text in the main unit.
		if json.Valid([]byte(item.UnitDecimal)) {
			properties["unitAmount"] = json.Number(item.UnitDecimal)
		} else if item.UnitPrice != nil {
			digits.Set(properties, "unitAmount", *item.UnitPrice, s.CurrencyCode)
		}
		return properties, map[string]string{"price": item.ItemPrice}
	}
	return properties, nil
}

func setTime(properties map[string]any, name string, seconds int64) {
	if seconds > 0 {
		properties[name] = time.Unix(seconds, 0).UTC().Format(time.RFC3339)
	}
}

// ResolveNotification reads the plan of the subscription's item price: an event names no more than
// the price.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	action, facts, ok := billing.Open(req.GetReference())
	if !ok {
		return nil, errResponse
	}
	if facts.Email == "" {
		return billing.Ignore("the customer has no email address"), nil
	}
	if price := facts.Read["price"]; price != "" {
		s, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
		if !ok {
			return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
		}
		issue, err := a.plan(ctx, s, price, facts.Properties)
		if err != nil {
			return nil, err
		}
		if issue != nil {
			return &v1.ResolveNotificationResponse{Issue: issue}, nil
		}
	}
	return billing.Record(billing.Fact{
		ID: facts.ID, At: facts.At, Action: action, Email: facts.Email, Name: facts.Name, Properties: facts.Properties,
	})
}

// plan adds the product and the plan's name of the item price. One that is gone is left out.
func (a *Adapter) plan(ctx context.Context, s account, price string, properties map[string]any) (*v1.Issue, error) {
	var found struct {
		ItemPrice struct {
			Item string `json:"item_id"`
		} `json:"item_price"`
	}
	answer, err := a.get(ctx, s, "/item_prices/"+url.PathEscape(price), &found)
	if err != nil || answer.Issue != nil || found.ItemPrice.Item == "" {
		return missing(answer), err
	}
	properties["productId"] = found.ItemPrice.Item
	var item struct {
		Item struct {
			Name         string
			ExternalName string `json:"external_name"`
		}
	}
	answer, err = a.get(ctx, s, "/items/"+url.PathEscape(found.ItemPrice.Item), &item)
	if name := item.Item.ExternalName; name != "" {
		properties["plan"] = name
	} else if item.Item.Name != "" {
		properties["plan"] = item.Item.Name
	}
	return missing(answer), err
}

func missing(answer exchange.Answer) *v1.Issue {
	switch answer.Status {
	case http.StatusNotFound:
		return nil
	// A site with Product Catalog 1.0 has no item prices to read.
	case http.StatusBadRequest:
		answer.Issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return answer.Issue
}
