package woocommerce

import (
	"encoding/json"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The fields of an order that are read, so that a page of orders stays small.
const orderFields = "id,status,currency,total,prices_include_tax,date_paid_gmt,date_modified_gmt,payment_method,billing,line_items"

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

// orderRecord is an order as the API lists it and as a webhook posts it.
type orderRecord struct {
	ID               int64
	Status           string
	Currency         string
	Total            string
	PricesIncludeTax bool   `json:"prices_include_tax"`
	DatePaidGMT      string `json:"date_paid_gmt"`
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
}

func (o orderRecord) recordID() int64 { return o.ID }

// normalized is the order as a paid fact with the time it was paid, or nil when it is not one: unpaid,
// taken back, or with an amount or currency the contract cannot hold. A later change of status, such
// as to completed, leaves the fact as it was.
func (o orderRecord) normalized() (*v1.Order, time.Time) {
	switch o.Status {
	case "refunded", "cancelled", "failed", "trash":
		return nil, time.Time{}
	}
	// WooCommerce leaves cash on delivery undated until the order is completed, but only through a filter
	// of the gateway, which a status changed by other code can miss.
	if o.PaymentMethod == "cod" && o.Status != "completed" {
		return nil, time.Time{}
	}
	paid, err := time.Parse(gmtLayout, o.DatePaidGMT)
	if err != nil || o.ID <= 0 || !currencyCode.MatchString(o.Currency) || !money.MatchString(o.Total) {
		return nil, time.Time{}
	}
	modified, err := time.Parse(gmtLayout, o.DateModifiedGMT)
	if err != nil {
		return nil, time.Time{}
	}
	order := &v1.Order{
		ExternalId: strconv.FormatInt(o.ID, 10), OccurredAt: paid.Format(time.RFC3339Nano),
		UpdatedAt: modified.Format(time.RFC3339Nano),
		Currency:  o.Currency, Total: o.Total, Email: o.Billing.Email,
	}
	// A line's SKU is left out: the API reads it from the product as it is now, so changing it would
	// make a later delivery another fact about the same order.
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
	return order, paid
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
