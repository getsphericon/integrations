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
	// The most records one batch read takes.
	batchSize = 100
	// How long Square may still be adding the customer to a payment, as it does on its own time.
	customerDelay = 5 * time.Minute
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
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	ClosedAt   string `json:"closed_at"`
	CustomerID string `json:"customer_id"`
	Total      *money `json:"total_money"`
	// The sale of an order less what it returns.
	Net struct {
		Total *money `json:"total_money"`
	} `json:"net_amounts"`
	LineItems []lineRecord `json:"line_items"`
	Tenders   []tenderRecord
	Returns   []struct {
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
	// The order names nobody yet, and Square may still add the customer of its payment.
	awaiting bool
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

// reading keeps what one call has read, so that each record is read once.
type reading struct {
	a         *Adapter
	s         seller
	payments  map[string]*paymentRecord
	refunds   map[string]*refundRecord
	customers map[string]string
}

func (a *Adapter) reading(s seller) *reading {
	return &reading{a: a, s: s, payments: map[string]*paymentRecord{}, refunds: map[string]*refundRecord{}, customers: map[string]string{}}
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

// orders reads orders together. One that is gone is left out of the answer.
func (r *reading) orders(ctx context.Context, ids []string) ([]orderRecord, v1.CheckIssue, error) {
	var all []orderRecord
	for batch := range slices.Chunk(ids, batchSize) {
		var reply struct{ Orders []orderRecord }
		_, issue, err := r.a.call(ctx, r.s, http.MethodPost, "/v2/orders/batch-retrieve", nil, map[string]any{"order_ids": batch}, &reply)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		for _, order := range reply.Orders {
			if !slices.Contains(batch, order.ID) {
				return nil, issue, errResponse
			}
		}
		all = append(all, reply.Orders...)
	}
	return all, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// payment is nil when there is none of the id.
func (r *reading) payment(ctx context.Context, id string) (*paymentRecord, v1.CheckIssue, error) {
	if payment, known := r.payments[id]; known {
		return payment, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	var reply struct{ Payment *paymentRecord }
	gone, issue, err := r.a.one(ctx, r.s, "/v2/payments/", id, &reply)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		if !gone && reply.Payment == nil {
			return nil, issue, errResponse
		}
		r.payments[id] = reply.Payment
	}
	return reply.Payment, issue, err
}

func (r *reading) refund(ctx context.Context, id string) (*refundRecord, v1.CheckIssue, error) {
	if refund, known := r.refunds[id]; known {
		return refund, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	var reply struct{ Refund *refundRecord }
	gone, issue, err := r.a.one(ctx, r.s, "/v2/refunds/", id, &reply)
	if err == nil && issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		if !gone && reply.Refund == nil {
			return nil, issue, errResponse
		}
		r.refunds[id] = reply.Refund
	}
	return reply.Refund, issue, err
}

// emails reads the addresses of the customers not read yet, together. A deleted one has none.
func (r *reading) emails(ctx context.Context, ids []string) (v1.CheckIssue, error) {
	var missing []string
	for _, id := range ids {
		if _, known := r.customers[id]; !known && id != "" && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	for batch := range slices.Chunk(missing, batchSize) {
		var reply struct {
			Responses map[string]struct {
				Customer *customerRecord
				Errors   []struct{ Code string }
			}
		}
		_, issue, err := r.a.call(ctx, r.s, http.MethodPost, "/v2/customers/bulk-retrieve", nil, map[string]any{"customer_ids": batch}, &reply)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, err
		}
		for _, id := range batch {
			answer, answered := reply.Responses[id]
			switch {
			case answered && answer.Customer != nil:
				r.customers[id] = answer.Customer.Email
			case answered && len(answer.Errors) != 0 && answer.Errors[0].Code == "NOT_FOUND":
				r.customers[id] = ""
			default:
				return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
			}
		}
	}
	return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// receipt is what an order's payments say of it.
type receipt struct {
	received   bool
	paid       time.Time
	updated    time.Time
	refunds    []refundRecord
	customers  []string
	buyerEmail string
	// When the last payment with no customer was made.
	unnamed time.Time
}

// soldNothing tells that an order gives back at least as much as it sells: an exchange that sold
// nothing more, or a return.
func (o orderRecord) soldNothing() bool {
	return len(o.Returns) != 0 && o.Net.Total != nil && o.Net.Total.Amount <= 0
}

func (r *reading) receipt(ctx context.Context, o orderRecord) (receipt, v1.CheckIssue, error) {
	const unspecified = v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	out := receipt{customers: []string{o.CustomerID}}
	out.updated, _ = time.Parse(time.RFC3339Nano, o.UpdatedAt)
	if o.State == "DRAFT" || o.soldNothing() {
		return out, unspecified, nil
	}
	changed := func(raw string) {
		if at, err := time.Parse(time.RFC3339Nano, raw); err == nil && at.After(out.updated) {
			out.updated = at
		}
	}
	var onTender []string
	for _, tender := range o.Tenders {
		if tender.Type == "NO_SALE" {
			continue
		}
		payment, issue, err := r.payment(ctx, cmp.Or(tender.PaymentID, tender.ID))
		if err != nil || issue != unspecified {
			return out, issue, err
		}
		made := tender.CreatedAt
		if payment == nil {
			// A tender with no payment of its own, so its card says whether the money was taken.
			if status := tender.Card.Status; status != "" && status != "CAPTURED" {
				continue
			}
			payment = &paymentRecord{}
		} else {
			if payment.Status != completed {
				continue
			}
			made = cmp.Or(payment.CreatedAt, made)
			changed(payment.UpdatedAt)
		}
		out.received = true
		at, err := time.Parse(time.RFC3339Nano, made)
		if err == nil && (out.paid.IsZero() || at.Before(out.paid)) {
			out.paid = at
		}
		if payment.CustomerID == "" && err == nil && at.After(out.unnamed) {
			out.unnamed = at
		}
		out.customers = append(out.customers, payment.CustomerID)
		onTender = append(onTender, tender.CustomerID)
		out.buyerEmail = cmp.Or(out.buyerEmail, payment.BuyerEmail)
		for _, id := range payment.RefundIDs {
			refund, issue, err := r.refund(ctx, id)
			if err != nil || issue != unspecified {
				return out, issue, err
			}
			if refund != nil && refund.Status == completed {
				out.refunds = append(out.refunds, *refund)
				changed(refund.UpdatedAt)
			}
		}
	}
	out.customers = slices.DeleteFunc(append(out.customers, onTender...), func(id string) bool { return id == "" })
	return out, unspecified, nil
}

// report reads the orders' payments, their refunds and their buyers, and tells what each order says.
// An order counts once money of it was received, by card, cash or a payment the seller took elsewhere
// and recorded, whatever happened to it afterwards.
func (r *reading) report(ctx context.Context, orders []orderRecord) ([]finding, v1.CheckIssue, error) {
	receipts := make([]receipt, len(orders))
	var buyers []string
	for i, o := range orders {
		var issue v1.CheckIssue
		var err error
		if receipts[i], issue, err = r.receipt(ctx, o); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		if receipts[i].received {
			buyers = append(buyers, receipts[i].customers...)
		}
	}
	if issue, err := r.emails(ctx, buyers); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	found := make([]finding, len(orders))
	for i, o := range orders {
		found[i] = r.finding(o, receipts[i])
	}
	return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// buyer is the email address of who bought: of the order's customer profile, then of the payment's,
// then the one given with the payment, then of a pickup by one of those customers. Another who
// collects, or a recipient of a shipment, may be someone else.
func (r *reading) buyer(o orderRecord, paid receipt) string {
	for _, id := range paid.customers {
		if email := r.customers[id]; email != "" {
			return email
		}
	}
	if paid.buyerEmail != "" {
		return paid.buyerEmail
	}
	for _, fulfillment := range o.Fulfillments {
		if recipient := fulfillment.Pickup.Recipient; slices.Contains(paid.customers, recipient.CustomerID) && recipient.Email != "" {
			return recipient.Email
		}
	}
	return ""
}

func (r *reading) finding(o orderRecord, paid receipt) finding {
	if o.soldNothing() {
		return finding{ignored: "the order sold nothing more than it returned"}
	}
	if !paid.received {
		return finding{ignored: "the order was not paid"}
	}
	email := r.buyer(o, paid)
	if email == "" {
		return finding{
			ignored:  "the order names no email address",
			awaiting: len(paid.customers) == 0 && time.Since(paid.unnamed) < customerDelay,
		}
	}
	// An exchange's total_money is the price of what it sells, not what was bought: the net of it is,
	// and no lines, as those of the new goods would claim more.
	sum, lines := o.Total, o.LineItems
	if len(o.Returns) != 0 {
		sum, lines = o.Net.Total, nil
	}
	created, err := time.Parse(time.RFC3339Nano, o.CreatedAt)
	if err != nil || paid.updated.IsZero() || sum == nil {
		return finding{skipped: invalid}
	}
	if paid.paid.IsZero() {
		paid.paid = created
	}
	total, reason := decimal(*sum)
	if reason != 0 {
		return finding{skipped: reason}
	}
	order := &v1.Order{
		ExternalId: o.ID, OccurredAt: paid.paid.UTC().Format(time.RFC3339Nano), UpdatedAt: paid.updated.UTC().Format(time.RFC3339Nano),
		Currency: sum.Currency, Total: total, Email: email,
	}
	if o.State == "CANCELED" {
		order.CancelledAt = order.UpdatedAt
		if closed, err := time.Parse(time.RFC3339Nano, o.ClosedAt); err == nil {
			order.CancelledAt = closed.UTC().Format(time.RFC3339Nano)
		}
	}
	for _, line := range lines {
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
	slices.SortFunc(paid.refunds, func(a, b refundRecord) int { return cmp.Compare(a.ID, b.ID) })
	for _, refund := range paid.refunds {
		total, reason := decimal(refund.Amount)
		made, err := time.Parse(time.RFC3339Nano, refund.CreatedAt)
		if reason != 0 || err != nil || refund.ID == "" {
			return finding{skipped: cmp.Or(reason, invalid)}
		}
		if refund.Amount.Amount == 0 {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{ExternalId: refund.ID, OccurredAt: made.UTC().Format(time.RFC3339Nano), Total: total})
	}
	return finding{order: order}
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
