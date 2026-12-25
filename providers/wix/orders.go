package wix

import (
	"cmp"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	ordersSearchPath = "/ecom/v1/orders/search"
	orderPath        = "/ecom/v1/orders/"
	transactionsPath = "/ecom/v1/payments/list-by-ids"

	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

type price struct{ Amount string }

type orderRecord struct {
	ID             string
	CreatedDate    time.Time
	PurchasedDate  time.Time
	UpdatedDate    time.Time
	Status         string
	PaymentStatus  string
	Currency       string
	Demo           bool
	PriceSummary   struct{ Total price }
	BalanceSummary struct{ Paid, Refunded price }
	BuyerInfo      struct{ Email string }
	LineItems      []lineRecord
}

type lineRecord struct {
	ProductName      struct{ Original string }
	CatalogReference struct {
		CatalogItemID string
		// The options differ by catalog; a store names the variant here.
		Options map[string]any
	}
	Quantity           json.Number
	Price              price
	PhysicalProperties struct{ Sku string }
}

type refundRecord struct {
	ID           string
	CreatedDate  time.Time
	Transactions []struct {
		Amount       price
		RefundStatus string
	}
}

func nonZero(value string) bool { return strings.Trim(value, "0.") != "" }

func (o orderRecord) paidInFull() bool {
	switch o.PaymentStatus {
	case "PAID", "PARTIALLY_REFUNDED", "FULLY_REFUNDED":
		return true
	}
	return false
}

func (o orderRecord) wasRefunded() bool {
	return nonZero(o.BalanceSummary.Refunded.Amount) ||
		o.PaymentStatus == "PARTIALLY_REFUNDED" || o.PaymentStatus == "FULLY_REFUNDED"
}

// wasPaid tells whether money was received for the order, whatever happened to it afterwards. One paid
// only in part is a deposit: it counts once money of it was returned or it was cancelled, so that
// neither is lost. A test order, a rejected one and a checkout not completed never count.
func (o orderRecord) wasPaid() bool {
	if o.Demo || o.Status == "REJECTED" || o.Status == "PENDING" {
		return false
	}
	if o.paidInFull() {
		return nonZero(o.PriceSummary.Total.Amount) || nonZero(o.BalanceSummary.Paid.Amount)
	}
	return nonZero(o.BalanceSummary.Paid.Amount) && (o.Status == "CANCELED" || o.wasRefunded())
}

// total is the order's price, or what was paid of it where that is less: a deposit, also one since
// refunded, which Wix may give a refunded status. The sum paid includes payments refunded later.
func (o orderRecord) total() string {
	price, paid := o.PriceSummary.Total.Amount, o.BalanceSummary.Paid.Amount
	if !o.paidInFull() || (o.wasRefunded() && nonZero(paid) && less(paid, price)) {
		return paid
	}
	return price
}

func less(a, b string) bool {
	x, xOK := new(big.Rat).SetString(a)
	y, yOK := new(big.Rat).SetString(b)
	return xOK && yOK && x.Cmp(y) < 0
}

// amount is a decimal without trailing zeros, or the reason it cannot be reported.
func amount(value string) (string, v1.SkippedRecordReason) {
	switch {
	case money.MatchString(value):
		if strings.Contains(value, ".") {
			value = strings.TrimRight(strings.TrimRight(value, "0"), ".")
		}
		return value, 0
	case money.MatchString(strings.TrimPrefix(value, "-")):
		return "", unrepresentable
	default:
		return "", invalid
	}
}

// settled tells whether none of the refund's transactions is still under way. A caller records a
// refund once, so one is reported only with all it gave back.
func (r refundRecord) settled() bool {
	for _, transaction := range r.Transactions {
		switch transaction.RefundStatus {
		case "PENDING", "STARTED", "SCHEDULED":
			return false
		}
	}
	return true
}

// returned is the money the refund gave back: the transactions that succeeded.
func (r refundRecord) returned() (string, v1.SkippedRecordReason) {
	sum := new(big.Rat)
	for _, transaction := range r.Transactions {
		if transaction.RefundStatus != "SUCCEEDED" {
			continue
		}
		value, reason := amount(transaction.Amount.Amount)
		if reason != 0 {
			return "", reason
		}
		part, _ := new(big.Rat).SetString(value)
		sum.Add(sum, part)
	}
	// No currency has more than three decimals.
	return amount(sum.FloatString(3))
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// occurred is when the order was bought: an order brought over from another system keeps that time
// apart from the one it was created at here.
func (o orderRecord) occurred() time.Time {
	if !o.PurchasedDate.IsZero() {
		return o.PurchasedDate
	}
	return o.CreatedDate
}

// normalized is a paid order with its refunds as it stands now, or the reason the contract cannot have
// it.
func (o orderRecord) normalized(refunds []refundRecord) (*v1.Order, v1.SkippedRecordReason) {
	if !guid.MatchString(o.ID) || o.occurred().IsZero() || o.UpdatedDate.IsZero() || o.Currency == "" {
		return nil, invalid
	}
	// An order names its person by email alone.
	if o.BuyerInfo.Email == "" || !currencyCode.MatchString(o.Currency) {
		return nil, unrepresentable
	}
	total, reason := amount(o.total())
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		// Wix does not say on the order when it was paid.
		ExternalId: o.ID, OccurredAt: stamp(o.occurred()), UpdatedAt: stamp(o.UpdatedDate),
		Currency: o.Currency, Total: total, Email: o.BuyerInfo.Email,
	}
	if o.Status == "CANCELED" {
		order.CancelledAt = order.UpdatedAt
	}
	for _, line := range o.LineItems {
		unit, priceReason := amount(line.Price.Amount)
		quantity, quantityReason := amount(line.Quantity.String())
		if priceReason != 0 || quantityReason != 0 || !nonZero(quantity) {
			continue
		}
		variant, _ := line.CatalogReference.Options["variantId"].(string)
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: line.CatalogReference.CatalogItemID, VariantId: variant,
			Name: line.ProductName.Original, Sku: line.PhysicalProperties.Sku, Quantity: quantity, UnitPrice: unit,
		})
	}
	slices.SortFunc(refunds, func(a, b refundRecord) int {
		return cmp.Or(a.CreatedDate.Compare(b.CreatedDate), cmp.Compare(a.ID, b.ID))
	})
	for _, refund := range refunds {
		if !refund.settled() {
			continue
		}
		total, reason := refund.returned()
		if reason != 0 || refund.ID == "" || refund.CreatedDate.IsZero() {
			return nil, cmp.Or(reason, invalid)
		}
		if total == "0" {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{ExternalId: refund.ID, OccurredAt: stamp(refund.CreatedDate), Total: total})
	}
	return order, 0
}

// refunds reads the refunds of at most a page of orders, by the order's ID. Wix leaves out an order
// the key may not read, so one without an entry was not read.
func (a *Adapter) refunds(ctx context.Context, s site, orders []string) (map[string][]refundRecord, v1.CheckIssue, error) {
	all := make(map[string][]refundRecord)
	if len(orders) == 0 {
		return all, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	var reply struct {
		OrderTransactions []struct {
			OrderID string
			Refunds []refundRecord
		}
	}
	_, issue, err := a.call(ctx, s, http.MethodPost, transactionsPath, map[string][]string{"orderIds": orders}, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, err
	}
	for _, row := range reply.OrderTransactions {
		all[row.OrderID] = row.Refunds
	}
	return all, issue, nil
}

func (a *Adapter) readOrders(ctx context.Context, s site, p period, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	var reply struct {
		Orders   []orderRecord
		Metadata *cursorMetadata
	}
	_, issue, err := a.call(ctx, s, http.MethodPost, ordersSearchPath, searchRequest{Search: p.page(checkpoint, orderPageSize)}, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if reply.Metadata == nil {
		return nil, errResponse
	}
	next, ok := reply.Metadata.next(string(checkpoint))
	if !ok {
		return nil, errResponse
	}
	if len(next) > maxCheckpoint {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	var paid []orderRecord
	var refunded []string
	for _, row := range reply.Orders {
		if !row.wasPaid() || p.after(row.UpdatedDate) || (!p.before.IsZero() && !row.occurred().Before(p.before)) {
			continue
		}
		paid = append(paid, row)
		if row.wasRefunded() {
			refunded = append(refunded, row.ID)
		}
	}
	refunds, issue, err := a.refunds(ctx, s, refunded)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{Complete: next == "", Checkpoint: []byte(next)}
	for _, row := range paid {
		order, reason := row.normalized(refunds[row.ID])
		// Without its refunds a refunded order would be recorded as one never refunded.
		if _, read := refunds[row.ID]; row.wasRefunded() && !read {
			order, reason = nil, unrepresentable
		}
		if order == nil {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: row.ID, Reason: reason},
			}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	return out, nil
}
