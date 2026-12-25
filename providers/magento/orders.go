package magento

import (
	"cmp"
	"encoding/json"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// A credit memo's state once the money is returned.
	memoRefunded = 2

	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// orderRecord is an order as the API lists it. The base amounts are in the store's own currency.
type orderRecord struct {
	EntityID      int64       `json:"entity_id"`
	State         string      `json:"state"`
	Currency      string      `json:"base_currency_code"`
	GrandTotal    json.Number `json:"base_grand_total"`
	TotalPaid     json.Number `json:"base_total_paid"`
	TotalRefunded json.Number `json:"base_total_refunded"`
	// What a cancellation left unpaid.
	TotalCanceled json.Number `json:"base_total_canceled"`
	// Adobe Commerce takes these off the grand total. Its reference shows them on the order and among
	// its extension attributes.
	credit
	Extension     credit `json:"extension_attributes"`
	CustomerEmail string `json:"customer_email"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	Items         []item `json:"items"`
}

// credit is what store credit and gift cards paid of an amount, in Adobe Commerce.
type credit struct {
	StoreCredit json.Number `json:"base_customer_balance_amount"`
	GiftCards   json.Number `json:"base_gift_cards_amount"`
}

type item struct {
	ItemID       int64       `json:"item_id"`
	ParentItemID int64       `json:"parent_item_id"`
	ProductID    int64       `json:"product_id"`
	ProductType  string      `json:"product_type"`
	Name         string      `json:"name"`
	SKU          string      `json:"sku"`
	Quantity     json.Number `json:"qty_ordered"`
	Canceled     json.Number `json:"qty_canceled"`
	Price        json.Number `json:"base_price"`
	PriceInclTax json.Number `json:"base_price_incl_tax"`
}

type creditMemo struct {
	EntityID   int64       `json:"entity_id"`
	OrderID    int64       `json:"order_id"`
	State      int         `json:"state"`
	GrandTotal json.Number `json:"base_grand_total"`
	CreatedAt  string      `json:"created_at"`
	Extension  credit      `json:"extension_attributes"`
}

func (o orderRecord) id() int64 { return o.EntityID }

// number is the amount Magento sent, and zero for one it left out.
func number(value json.Number) *big.Rat {
	n, ok := new(big.Rat).SetString(value.String())
	if !ok {
		return new(big.Rat)
	}
	return n
}

func positive(value json.Number) bool { return number(value).Sign() > 0 }

// wasPaid tells whether the store holds the money of the order, or held it: all of it, all that a
// cancellation left, or any of which some was returned. An order partly invoiced and then canceled
// stays "processing" or "complete".
func (o orderRecord) wasPaid() bool {
	switch {
	case positive(o.TotalRefunded):
		return true
	case o.TotalPaid == "":
		return false
	}
	due := number(o.GrandTotal)
	if positive(o.TotalCanceled) {
		if !positive(o.TotalPaid) {
			return false
		}
		due.Sub(due, number(o.TotalCanceled))
	}
	return number(o.TotalPaid).Cmp(due) >= 0
}

// received is the money received for the order: the grand total, or what was paid of a partly paid
// one, with what store credit and gift cards paid.
func (o orderRecord) received() (string, v1.SkippedRecordReason) {
	money := o.GrandTotal
	if positive(o.TotalPaid) && number(o.TotalPaid).Cmp(number(o.GrandTotal)) < 0 {
		money = o.TotalPaid
	}
	return withCredit(money, cmp.Or(o.Extension.StoreCredit, o.StoreCredit), cmp.Or(o.Extension.GiftCards, o.GiftCards))
}

func withCredit(money json.Number, parts ...json.Number) (string, v1.SkippedRecordReason) {
	value, reason := amount(money)
	if reason != 0 {
		return "", reason
	}
	sum := number(json.Number(value))
	for _, part := range parts {
		sum.Add(sum, number(part))
	}
	return amount(json.Number(sum.FloatString(4)))
}

// amount is a decimal of an amount Magento sent as a number, or the reason it cannot be reported.
func amount(value json.Number) (string, v1.SkippedRecordReason) {
	n, ok := new(big.Rat).SetString(value.String())
	switch {
	case !ok:
		return "", invalid
	case n.Sign() < 0:
		return "", unrepresentable
	}
	// Magento keeps four decimals.
	text := n.FloatString(4)
	return strings.TrimRight(strings.TrimRight(text, "0"), "."), 0
}

// normalized is a paid order as it stands now, or the reason the contract cannot have it.
func (o orderRecord) normalized(memos []creditMemo) (*v1.Order, v1.SkippedRecordReason) {
	created, createdErr := time.Parse(timeLayout, o.CreatedAt)
	updated, updatedErr := time.Parse(timeLayout, o.UpdatedAt)
	if o.EntityID <= 0 || createdErr != nil || updatedErr != nil || o.Currency == "" {
		return nil, invalid
	}
	if !currencyCode.MatchString(o.Currency) {
		return nil, unrepresentable
	}
	total, reason := o.received()
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		// Magento keeps no time of payment on the order.
		ExternalId: strconv.FormatInt(o.EntityID, 10), OccurredAt: created.Format(time.RFC3339Nano),
		UpdatedAt: updated.Format(time.RFC3339Nano),
		Currency:  o.Currency, Total: total, Email: o.CustomerEmail,
	}
	if o.State == "canceled" {
		order.CancelledAt = order.UpdatedAt
	}
	// A configurable product's line has a child line that names the chosen variant.
	variants := make(map[int64]int64)
	for _, child := range o.Items {
		if child.ParentItemID != 0 {
			variants[child.ParentItemID] = child.ProductID
		}
	}
	for _, line := range o.Items {
		if line.ParentItemID != 0 {
			continue
		}
		price, priceReason := amount(cmp.Or(line.PriceInclTax, line.Price))
		// The units that stand: those a cancellation removed are gone.
		standing := json.Number(number(line.Quantity).Sub(number(line.Quantity), number(line.Canceled)).FloatString(4))
		quantity, quantityReason := amount(standing)
		if priceReason != 0 || quantityReason != 0 || !positive(standing) {
			continue
		}
		out := &v1.OrderLine{
			ProductId: optionalID(line.ProductID), Name: line.Name, Sku: line.SKU, Quantity: quantity, UnitPrice: price,
		}
		if line.ProductType == "configurable" {
			out.VariantId = optionalID(variants[line.ItemID])
		}
		order.Lines = append(order.Lines, out)
	}
	for _, memo := range memos {
		if memo.State != memoRefunded {
			continue
		}
		total, reason := withCredit(memo.GrandTotal, memo.Extension.StoreCredit, memo.Extension.GiftCards)
		made, err := time.Parse(timeLayout, memo.CreatedAt)
		if reason != 0 || err != nil {
			return nil, cmp.Or(reason, invalid)
		}
		if total == "0" {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{
			ExternalId: strconv.FormatInt(memo.EntityID, 10), OccurredAt: made.Format(time.RFC3339Nano), Total: total,
		})
	}
	return order, 0
}

func optionalID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}
