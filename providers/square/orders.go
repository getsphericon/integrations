package square

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

const (
	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE

	completed = "COMPLETED"
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	quantity     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

type money struct {
	Amount   int64
	Currency string
}

type orderRecord struct {
	ID         string
	State      string
	CreatedAt  string       `json:"created_at"`
	UpdatedAt  string       `json:"updated_at"`
	ClosedAt   string       `json:"closed_at"`
	CustomerID string       `json:"customer_id"`
	Total      *money       `json:"total_money"`
	LineItems  []lineRecord `json:"line_items"`
	Tenders    []tenderRecord
	Returns    []struct {
		Source string `json:"source_order_id"`
	}
	Fulfillments []struct {
		Pickup struct {
			Recipient struct {
				CustomerID string `json:"customer_id"`
				Email      string `json:"email_address"`
			}
		} `json:"pickup_details"`
	}
}

type lineRecord struct {
	Name     string
	ItemType string `json:"item_type"`
	Quantity string
	Variant  string `json:"catalog_object_id"`
	Price    *money `json:"base_price_money"`
}

type tenderRecord struct {
	ID         string
	PaymentID  string `json:"payment_id"`
	Type       string
	CustomerID string                  `json:"customer_id"`
	CreatedAt  string                  `json:"created_at"`
	Card       struct{ Status string } `json:"card_details"`
}

type paymentRecord struct {
	ID         string
	Status     string
	OrderID    string   `json:"order_id"`
	CustomerID string   `json:"customer_id"`
	BuyerEmail string   `json:"buyer_email_address"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
	RefundIDs  []string `json:"refund_ids"`
}

type refundRecord struct {
	ID        string
	Status    string
	Amount    money  `json:"amount_money"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// finding is what an order says: the order to report, or why the contract cannot have it, or why it
// is none to report.
type finding struct {
	order   *v1.Order
	skipped v1.SkippedRecordReason
	ignored string
}

// sources are the orders this one returns or exchanges goods of.
func (o orderRecord) sources() []string {
	var ids []string
	for _, returned := range o.Returns {
		if returned.Source != "" && returned.Source != o.ID && !slices.Contains(ids, returned.Source) {
			ids = append(ids, returned.Source)
		}
	}
	return ids
}

// one reads a record by its id, and tells whether it is gone.
func (a *Adapter) one(ctx context.Context, s seller, path, id string, output any) (bool, v1.CheckIssue, error) {
	status, issue, err := a.call(ctx, s, http.MethodGet, path+url.PathEscape(id), nil, nil, output)
	if err == nil && status == http.StatusNotFound {
		return true, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	return false, issue, err
}

func (a *Adapter) order(ctx context.Context, s seller, id string) (orderRecord, bool, v1.CheckIssue, error) {
	var reply struct{ Order orderRecord }
	gone, issue, err := a.one(ctx, s, "/v2/orders/", id, &reply)
	if !gone && err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && reply.Order.ID != id {
		return reply.Order, false, issue, errResponse
	}
	return reply.Order, gone, issue, err
}

// report reads the order's payments, their refunds and its buyer. An order counts once money of it
// was received, by card, cash or a payment the seller took elsewhere and recorded, whatever happened
// to it afterwards.
func (a *Adapter) report(ctx context.Context, s seller, o orderRecord, buyers map[string]string) (finding, v1.CheckIssue, error) {
	const unspecified = v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	none := func(reason string) (finding, v1.CheckIssue, error) { return finding{ignored: reason}, unspecified, nil }
	failed := func(issue v1.CheckIssue, err error) (finding, v1.CheckIssue, error) { return finding{}, issue, err }
	if o.State == "DRAFT" {
		return none("the order was not paid")
	}
	var received bool
	var paid time.Time
	var refunds []refundRecord
	var customerID, buyerEmail string
	updated, _ := time.Parse(time.RFC3339Nano, o.UpdatedAt)
	changed := func(raw string) {
		if at, err := time.Parse(time.RFC3339Nano, raw); err == nil && at.After(updated) {
			updated = at
		}
	}
	for _, tender := range o.Tenders {
		if tender.Type == "NO_SALE" {
			continue
		}
		var reply struct{ Payment paymentRecord }
		gone, issue, err := a.one(ctx, s, "/v2/payments/", cmp.Or(tender.PaymentID, tender.ID), &reply)
		if err != nil || issue != unspecified {
			return failed(issue, err)
		}
		payment := reply.Payment
		made := tender.CreatedAt
		if gone {
			// A tender with no payment of its own, so its card says whether the money was taken.
			if status := tender.Card.Status; status != "" && status != "CAPTURED" {
				continue
			}
		} else {
			if payment.Status != completed {
				continue
			}
			made = cmp.Or(payment.CreatedAt, made)
			changed(payment.UpdatedAt)
		}
		received = true
		if at, err := time.Parse(time.RFC3339Nano, made); err == nil && (paid.IsZero() || at.Before(paid)) {
			paid = at
		}
		customerID = cmp.Or(customerID, payment.CustomerID, tender.CustomerID)
		buyerEmail = cmp.Or(buyerEmail, payment.BuyerEmail)
		for _, id := range payment.RefundIDs {
			var reply struct{ Refund refundRecord }
			gone, issue, err := a.one(ctx, s, "/v2/refunds/", id, &reply)
			if err != nil || issue != unspecified {
				return failed(issue, err)
			}
			if !gone && reply.Refund.Status == completed {
				refunds = append(refunds, reply.Refund)
				changed(reply.Refund.UpdatedAt)
			}
		}
	}
	if !received {
		return none("the order was not paid")
	}
	email, issue, err := a.buyer(ctx, s, o, cmp.Or(o.CustomerID, customerID), buyerEmail, buyers)
	if err != nil || issue != unspecified {
		return failed(issue, err)
	}
	if email == "" {
		return none("the order names no email address")
	}
	created, err := time.Parse(time.RFC3339Nano, o.CreatedAt)
	if err != nil || updated.IsZero() || o.Total == nil {
		return finding{skipped: invalid}, unspecified, nil
	}
	if paid.IsZero() {
		paid = created
	}
	total, reason := decimal(*o.Total)
	if reason != 0 {
		return finding{skipped: reason}, unspecified, nil
	}
	order := &v1.Order{
		ExternalId: o.ID, OccurredAt: paid.UTC().Format(time.RFC3339Nano), UpdatedAt: updated.UTC().Format(time.RFC3339Nano),
		Currency: o.Total.Currency, Total: total, Email: email,
	}
	if o.State == "CANCELED" {
		order.CancelledAt = order.UpdatedAt
		if closed, err := time.Parse(time.RFC3339Nano, o.ClosedAt); err == nil {
			order.CancelledAt = closed.UTC().Format(time.RFC3339Nano)
		}
	}
	for _, line := range o.LineItems {
		if line.Price == nil || !quantity.MatchString(line.Quantity) || strings.Trim(line.Quantity, "0.") == "" {
			continue
		}
		price, reason := decimal(*line.Price)
		if reason != 0 {
			continue
		}
		item := &v1.OrderLine{VariantId: line.Variant, Quantity: line.Quantity, UnitPrice: price}
		// The name of a custom amount is what the seller typed at the sale.
		if line.ItemType == "" || line.ItemType == "ITEM" && line.Variant != "" {
			item.Name = line.Name
		}
		order.Lines = append(order.Lines, item)
	}
	slices.SortFunc(refunds, func(a, b refundRecord) int { return cmp.Compare(a.ID, b.ID) })
	for _, refund := range refunds {
		total, reason := decimal(refund.Amount)
		made, err := time.Parse(time.RFC3339Nano, refund.CreatedAt)
		if reason != 0 || err != nil || refund.ID == "" {
			return finding{skipped: cmp.Or(reason, invalid)}, unspecified, nil
		}
		if refund.Amount.Amount == 0 {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{ExternalId: refund.ID, OccurredAt: made.UTC().Format(time.RFC3339Nano), Total: total})
	}
	return finding{order: order}, unspecified, nil
}

// buyer is the email address of who bought: of the customer profile, then the one given with the
// payment, then of who collects a pickup. A recipient of a shipment may be someone else.
func (a *Adapter) buyer(ctx context.Context, s seller, o orderRecord, customerID, paymentEmail string, buyers map[string]string) (string, v1.CheckIssue, error) {
	profile := func(id string) (string, v1.CheckIssue, error) {
		if id == "" {
			return "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if email, known := buyers[id]; known {
			return email, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		var reply struct{ Customer customerRecord }
		_, issue, err := a.one(ctx, s, "/v2/customers/", id, &reply)
		if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			buyers[id] = reply.Customer.Email
		}
		return reply.Customer.Email, issue, err
	}
	email, issue, err := profile(customerID)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || email != "" {
		return email, issue, err
	}
	if paymentEmail != "" {
		return paymentEmail, issue, nil
	}
	for _, fulfillment := range o.Fulfillments {
		recipient := fulfillment.Pickup.Recipient
		if recipient.Email != "" {
			return recipient.Email, issue, nil
		}
		if email, issue, err = profile(recipient.CustomerID); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || email != "" {
			return email, issue, err
		}
	}
	return "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// decimal turns Square's count of the smallest unit into main units.
func decimal(value money) (string, v1.SkippedRecordReason) {
	if value.Amount < 0 || value.Amount == math.MaxInt64 || !currencyCode.MatchString(value.Currency) {
		return "", unrepresentable
	}
	digits := 2
	switch value.Currency {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		digits = 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		digits = 3
	}
	return billing.Decimal(value.Amount, digits).String(), 0
}
