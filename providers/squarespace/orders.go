package squarespace

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type money struct {
	Currency string
	Value    json.Number
}

type orderRecord struct {
	ID          string
	CreatedOn   string
	ModifiedOn  string
	Email       string `json:"customerEmail"`
	Test        bool   `json:"testmode"`
	Fulfillment string `json:"fulfillmentStatus"`
	Payment     string `json:"paymentState"`
	Total       money  `json:"grandTotal"`
	Refunded    *money `json:"refundedTotal"`
	Lines       []struct {
		ProductID   string
		VariantID   string
		ProductName string
		SKU         string
		Quantity    json.Number
		Price       money `json:"unitPricePaid"`
	} `json:"lineItems"`
}

// amount is a decimal of the main unit, or the reason it cannot be reported.
func amount(value money) (string, v1.SkippedRecordReason) {
	number := value.Value.String()
	switch {
	case decimal.MatchString(number):
		return number, 0
	case decimal.MatchString(strings.TrimPrefix(number, "-")):
		return "", unrepresentable
	default:
		return "", invalid
	}
}

func positive(number string) bool {
	return decimal.MatchString(number) && strings.Trim(number, "0.") != ""
}

// paid tells whether money was received for the order. A test order is no sale, and one that cost
// nothing received none.
func (o orderRecord) paid() bool {
	if o.Test || o.Total.Value != "" && strings.Trim(o.Total.Value.String(), "0.") == "" {
		return false
	}
	switch o.Payment {
	case "PAID", "REFUNDED", "PARTIALLY_PAID", "REFUND_PENDING", "REFUND_FAILED":
		return true
	}
	return false
}

// refunded tells whether the order has refunds to read. The transactions do not say whether a refund
// went through, so none is taken while the order says one is pending or failed.
func (o orderRecord) refunded() bool {
	return o.Payment != "REFUND_PENDING" && o.Payment != "REFUND_FAILED" &&
		o.Refunded != nil && positive(o.Refunded.Value.String())
}

// normalized is a paid order as it stands now, without its refunds, or the reason the contract cannot
// have it.
func (o orderRecord) normalized() (*v1.Order, v1.SkippedRecordReason) {
	created, createdErr := time.Parse(time.RFC3339Nano, o.CreatedOn)
	modified, modifiedErr := time.Parse(time.RFC3339Nano, o.ModifiedOn)
	if createdErr != nil || modifiedErr != nil || o.Total.Currency == "" {
		return nil, invalid
	}
	if !currencyCode.MatchString(o.Total.Currency) {
		return nil, unrepresentable
	}
	total, reason := amount(o.Total)
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		// Squarespace's order does not say when it was paid.
		ExternalId: o.ID, OccurredAt: created.UTC().Format(time.RFC3339Nano), UpdatedAt: modified.UTC().Format(time.RFC3339Nano),
		Currency: o.Total.Currency, Total: total, Email: o.Email,
	}
	if o.Fulfillment == "CANCELED" {
		order.CancelledAt = order.UpdatedAt
	}
	for _, line := range o.Lines {
		price, reason := amount(line.Price)
		if reason != 0 || !positive(line.Quantity.String()) {
			continue
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: line.ProductID, VariantId: line.VariantID, Name: line.ProductName, Sku: line.SKU,
			Quantity: line.Quantity.String(), UnitPrice: price,
		})
	}
	return order, 0
}

// refunds reads the refunds of the order's payments, each with its own id and time.
func (a *Adapter) refunds(ctx context.Context, key, order string) ([]*v1.OrderRefund, v1.SkippedRecordReason, v1.CheckIssue, error) {
	var reply struct {
		Documents []struct {
			Order    string `json:"salesOrderId"`
			Payments []struct {
				Refunds []struct {
					ID     string
					Amount money
					At     string `json:"refundedOn"`
				}
			}
		}
		Pagination pagination
	}
	issue, err := a.call(ctx, key, "/1.0/commerce/transactions", url.Values{"orderId": {order}}, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, 0, issue, err
	}
	var out []*v1.OrderRefund
	for _, document := range reply.Documents {
		// An answer about other orders means the filter was not applied.
		if document.Order != order {
			return nil, 0, issue, errResponse
		}
		for _, payment := range document.Payments {
			for _, refund := range payment.Refunds {
				total, reason := amount(refund.Amount)
				made, err := time.Parse(time.RFC3339Nano, refund.At)
				if reason != 0 || err != nil || refund.ID == "" {
					return nil, cmp.Or(reason, invalid), issue, nil
				}
				if positive(total) {
					out = append(out, &v1.OrderRefund{ExternalId: refund.ID, OccurredAt: made.UTC().Format(time.RFC3339Nano), Total: total})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b *v1.OrderRefund) int { return cmp.Compare(a.GetExternalId(), b.GetExternalId()) })
	return out, 0, issue, nil
}

func (a *Adapter) readOrders(ctx context.Context, key string, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	var before time.Time
	if raw := window.GetOccurredBefore(); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return unsupported(), nil
		}
		before = parsed
	}
	query := url.Values{"paymentStates": {paymentStates}}
	changes := window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
	if changes {
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return unsupported(), nil
		}
		// A second wider on each side: Squarespace does not say whether its bounds are inclusive.
		query.Set("modifiedAfter", from.UTC().Add(-time.Second).Format(timeLayout))
		query.Set("modifiedBefore", until.UTC().Add(time.Second).Format(timeLayout))
	} else if before.IsZero() {
		return unsupported(), nil
	}
	// A cursor cannot be combined with any other parameter.
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 {
		query = url.Values{"cursor": {string(checkpoint)}}
	}
	var reply struct {
		Result     []orderRecord
		Pagination pagination
	}
	issue, err := a.call(ctx, key, "/1.0/commerce/orders", query, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	for _, row := range reply.Result {
		if row.ID == "" {
			return nil, errResponse
		}
		// An order without an email address, such as a sale at the counter, names nobody.
		if !row.paid() || row.Email == "" {
			continue
		}
		if created, err := time.Parse(time.RFC3339Nano, row.CreatedOn); err == nil && !changes && !created.Before(before) {
			continue
		}
		order, reason := row.normalized()
		if order != nil && row.refunded() {
			var issue v1.CheckIssue
			order.Refunds, reason, issue, err = a.refunds(ctx, key, row.ID)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.ReadImportPageResponse{Issue: issue}, err
			}
		}
		if reason != 0 {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: row.ID, Reason: reason},
			}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	if err := reply.Pagination.finish(out, req.GetCheckpoint()); err != nil {
		return nil, err
	}
	return out, nil
}
