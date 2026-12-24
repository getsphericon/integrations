package woocommerce

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// The fields of an order that are read, so that a page of orders stays small.
const orderFields = "id,status,currency,total,prices_include_tax,date_paid_gmt,date_completed_gmt,date_modified_gmt,payment_method,billing,line_items,refunds"

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

const (
	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

// orderRecord is an order as the API lists it and as a webhook posts it.
type orderRecord struct {
	ID               int64
	Status           string
	Currency         string
	Total            string
	PricesIncludeTax bool   `json:"prices_include_tax"`
	DatePaidGMT      string `json:"date_paid_gmt"`
	DateCompletedGMT string `json:"date_completed_gmt"`
	DateModifiedGMT  string `json:"date_modified_gmt"`
	PaymentMethod    string `json:"payment_method"`
	Billing          struct{ Email string }
	LineItems        []struct {
		Name        string
		ProductID   int64 `json:"product_id"`
		VariationID int64 `json:"variation_id"`
		Quantity    json.Number
		Subtotal    string
		SubtotalTax string `json:"subtotal_tax"`
	} `json:"line_items"`
	// The list names no time of a refund, and gives its amount with a minus sign.
	Refunds []refundRecord
}

type refundRecord struct {
	ID    int64
	Total string
}

func (o orderRecord) recordID() int64 { return o.ID }

// wasPaid tells whether the order was paid, whatever happened to it afterwards. An order in the trash
// is left out: the store's list does not show it, and the trash says nothing of the money.
func (o orderRecord) wasPaid() bool {
	// WooCommerce leaves cash on delivery undated until the order is completed, but only through a filter
	// of the gateway, which a status changed by other code can miss. The date of completion stays when the
	// order is refunded or cancelled later.
	if o.PaymentMethod == "cod" && o.Status != "completed" && o.DateCompletedGMT == "" {
		return false
	}
	// A failed order can be paid again, so it is neither a paid one nor a cancelled one.
	return o.Status != "trash" && o.Status != "failed" && o.DatePaidGMT != ""
}

// normalized is a paid order as it stands now with the time it was paid, or the reason the contract
// cannot have it.
func (o orderRecord) normalized() (*v1.Order, time.Time, v1.SkippedRecordReason) {
	skip := func(reason v1.SkippedRecordReason) (*v1.Order, time.Time, v1.SkippedRecordReason) {
		return nil, time.Time{}, reason
	}
	paid, err := time.Parse(gmtLayout, o.DatePaidGMT)
	if err != nil || o.ID <= 0 || o.Currency == "" {
		return skip(invalid)
	}
	modified, err := time.Parse(gmtLayout, o.DateModifiedGMT)
	if err != nil {
		return skip(invalid)
	}
	if !currencyCode.MatchString(o.Currency) {
		return skip(unrepresentable)
	}
	if reason := amountProblem(o.Total); reason != 0 {
		return skip(reason)
	}
	order := &v1.Order{
		ExternalId: strconv.FormatInt(o.ID, 10), OccurredAt: paid.Format(time.RFC3339Nano),
		UpdatedAt: modified.Format(time.RFC3339Nano),
		Currency:  o.Currency, Total: o.Total, Email: o.Billing.Email,
	}
	// WooCommerce keeps no time of a cancellation.
	if o.Status == "cancelled" {
		order.CancelledAt = order.UpdatedAt
	}
	// A line's SKU is left out: the API reads it from the product as it is now, so changing it would
	// make a later read another fact about the same order.
	for _, line := range o.LineItems {
		// A plugin may sell by weight, so a quantity can be a part of a unit.
		text := line.Quantity.String()
		quantity, ok := new(big.Rat).SetString(text)
		if !ok || !money.MatchString(text) || quantity.Sign() <= 0 {
			continue
		}
		amounts := []string{line.Subtotal}
		if o.PricesIncludeTax && line.SubtotalTax != "" {
			amounts = append(amounts, line.SubtotalTax)
		}
		price, ok := unitPrice(quantity, amounts...)
		if !ok {
			continue
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: optionalID(line.ProductID), VariantId: optionalID(line.VariationID),
			Name: line.Name, Quantity: text, UnitPrice: price,
		})
	}
	refunds := slices.Clone(o.Refunds)
	slices.SortFunc(refunds, func(a, b refundRecord) int {
		return cmp.Compare(a.ID, b.ID)
	})
	for _, refund := range refunds {
		total := strings.TrimPrefix(refund.Total, "-")
		if refund.ID <= 0 || !money.MatchString(total) {
			return skip(invalid)
		}
		// A refund that returns no money, such as one that only restocks, is none here.
		if strings.Trim(total, "0.") == "" {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{
			ExternalId: strconv.FormatInt(refund.ID, 10), OccurredAt: order.UpdatedAt, Total: total,
		})
	}
	return order, paid, 0
}

// amountProblem is why an amount cannot be reported, unspecified when it can.
func amountProblem(amount string) v1.SkippedRecordReason {
	switch {
	case money.MatchString(amount):
		return v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
	case money.MatchString(strings.TrimPrefix(amount, "-")):
		return unrepresentable
	default:
		return invalid
	}
}

// unitPrice is the price of one unit before discounts: WooCommerce gives a line's subtotal, without
// tax, and no unit price. It has the decimals of the amounts, and four more when they do not divide.
func unitPrice(quantity *big.Rat, amounts ...string) (string, bool) {
	sum, decimals := new(big.Rat), 0
	for _, amount := range amounts {
		value, ok := new(big.Rat).SetString(amount)
		if !ok || !money.MatchString(amount) {
			return "", false
		}
		sum.Add(sum, value)
		if _, fraction, found := strings.Cut(amount, "."); found {
			decimals = max(decimals, len(fraction))
		}
	}
	price := sum.Quo(sum, quantity).FloatString(decimals + 4)
	whole, fraction, _ := strings.Cut(price, ".")
	for len(fraction) > decimals && strings.HasSuffix(fraction, "0") {
		fraction = fraction[:len(fraction)-1]
	}
	if fraction == "" {
		return whole, true
	}
	return whole + "." + fraction, true
}

func optionalID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// deliveryID names a delivery by the snapshot it carries: a retry of the same snapshot keeps it, and
// any change, such as another refund, gives another.
func deliveryID(order *v1.Order) (string, error) {
	snapshot, err := proto.MarshalOptions{Deterministic: true}.Marshal(order)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(snapshot)
	return "order:" + hex.EncodeToString(sum[:]), nil
}
