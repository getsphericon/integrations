package insales

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

type orderRecord struct {
	ID                int64
	CreatedAt         string      `json:"created_at"`
	UpdatedAt         string      `json:"updated_at"`
	PaidAt            string      `json:"paid_at"`
	FinancialStatus   string      `json:"financial_status"`
	FulfillmentStatus string      `json:"fulfillment_status"`
	CurrencyCode      string      `json:"currency_code"`
	TotalPrice        json.Number `json:"total_price"`
	Client            struct{ Email string }
	Lines             []struct {
		ProductID int64 `json:"product_id"`
		VariantID int64 `json:"variant_id"`
		Title     string
		SKU       string
		Quantity  json.Number
		// The price of one unit before the order's discounts.
		SalePrice json.Number `json:"sale_price"`
	} `json:"order_lines"`
}

func (o orderRecord) key() (int64, string) { return o.ID, o.UpdatedAt }

// wasPaid tells whether the order was paid, whatever happened to it afterwards.
func (o orderRecord) wasPaid() bool {
	return o.FinancialStatus == "paid" || (o.cancelled() && o.PaidAt != "")
}

// cancelled tells whether the order was declined or its goods returned.
func (o orderRecord) cancelled() bool {
	return o.FulfillmentStatus == "declined" || o.FulfillmentStatus == "returned"
}

// normalized is a paid order as it stands now with the time it was paid, or the reason the contract
// cannot have it. InSales records no refunds.
func (o orderRecord) normalized() (*v1.Order, time.Time, v1.SkippedRecordReason) {
	skip := func(reason v1.SkippedRecordReason) (*v1.Order, time.Time, v1.SkippedRecordReason) {
		return nil, time.Time{}, reason
	}
	const invalid = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	paidAt := o.PaidAt
	// The time the order was placed stands for a payment the service did not date.
	if paidAt == "" {
		paidAt = o.CreatedAt
	}
	paid, paidErr := time.Parse(time.RFC3339Nano, paidAt)
	updated, updatedErr := time.Parse(time.RFC3339Nano, o.UpdatedAt)
	currency := o.CurrencyCode
	// The service still writes the rouble by its code of before 1998.
	if currency == "RUR" {
		currency = "RUB"
	}
	total := o.TotalPrice.String()
	if paidErr != nil || updatedErr != nil || o.ID <= 0 || currency == "" || total == "" {
		return skip(invalid)
	}
	if !currencyCode.MatchString(currency) || (strings.HasPrefix(total, "-") && money.MatchString(total[1:])) {
		return skip(v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE)
	}
	if !money.MatchString(total) {
		return skip(invalid)
	}
	order := &v1.Order{
		ExternalId: strconv.FormatInt(o.ID, 10), OccurredAt: paid.Format(time.RFC3339Nano),
		UpdatedAt: updated.Format(time.RFC3339Nano), Currency: currency, Total: total, Email: o.Client.Email,
	}
	// InSales keeps no time of a cancellation.
	if o.cancelled() {
		order.CancelledAt = order.UpdatedAt
	}
	for _, line := range o.Lines {
		quantity, price := line.Quantity.String(), line.SalePrice.String()
		if !money.MatchString(quantity) || strings.Trim(quantity, "0.") == "" || !money.MatchString(price) {
			continue
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: optionalID(line.ProductID), VariantId: optionalID(line.VariantID),
			Name: line.Title, Sku: line.SKU, Quantity: quantity, UnitPrice: price,
		})
	}
	return order, paid, 0
}

func optionalID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}
