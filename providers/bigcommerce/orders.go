package bigcommerce

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// Each order takes a read of its lines, so a page is small to stay within the time it may take.
	orderPageSize = 10
	linePageSize  = 250

	statusIncomplete        = 0
	statusRefunded          = 4
	statusCancelled         = 5
	statusDeclined          = 6
	statusCompleted         = 10
	statusPartiallyRefunded = 14

	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

// orderRecord is an order as the V2 API gives it.
type orderRecord struct {
	ID            int64
	DateCreated   string `json:"date_created"`
	DateModified  string `json:"date_modified"`
	StatusID      int    `json:"status_id"`
	PaymentStatus string `json:"payment_status"`
	// The currency the shopper pays in, which the amounts are in.
	Currency   string `json:"default_currency_code"`
	GrossTotal struct {
		IncTax json.Number `json:"inc_tax"`
	} `json:"gross_total"`
	TotalIncTax      json.Number            `json:"total_inc_tax"`
	StoreCredit      json.Number            `json:"store_credit_amount"`
	GiftCertificate  json.Number            `json:"gift_certificate_amount"`
	RefundedAmount   json.Number            `json:"refunded_amount"`
	PricesIncludeTax bool                   `json:"is_tax_inclusive_pricing"`
	IsDeleted        bool                   `json:"is_deleted"`
	BillingAddress   struct{ Email string } `json:"billing_address"`
}

type lineRecord struct {
	ProductID   int64 `json:"product_id"`
	VariantID   int64 `json:"variant_id"`
	Name, SKU   string
	Quantity    json.Number
	PriceExTax  json.Number `json:"price_ex_tax"`
	PriceIncTax json.Number `json:"price_inc_tax"`
}

type refundRecord struct {
	ID       int64
	OrderID  int64       `json:"order_id"`
	Total    json.Number `json:"total_amount"`
	Created  string
	Payments []struct {
		Amount   json.Number
		Declined bool `json:"is_declined"`
	}
}

// returned is the money the refund gave back: its total, or, when the payment provider declined some
// of its payments, the sum of the others.
func (r refundRecord) returned() (string, v1.SkippedRecordReason) {
	sum, declined := new(big.Rat), false
	for _, payment := range r.Payments {
		if payment.Declined {
			declined = true
			continue
		}
		value, ok := new(big.Rat).SetString(payment.Amount.String())
		if !ok {
			return "", invalid
		}
		sum.Add(sum, value)
	}
	if !declined {
		return amount(r.Total)
	}
	return amount(json.Number(sum.FloatString(4)))
}

// wasPaid tells whether money was received for the order, whatever happened to it afterwards. An
// archived order is left out, as the trash of other stores is.
func (o orderRecord) wasPaid() bool {
	if o.IsDeleted || o.StatusID == statusIncomplete || o.StatusID == statusDeclined {
		return false
	}
	switch strings.ToLower(o.PaymentStatus) {
	case "captured", "paid", "partially refunded", "refunded":
		return true
	case "":
		// A payment taken outside BigCommerce, such as cash on delivery, leaves no payment status:
		// the order counts once it is completed, or once money of it was returned.
		return o.StatusID == statusCompleted || o.StatusID == statusRefunded || o.StatusID == statusPartiallyRefunded ||
			nonZero(o.RefundedAmount)
	}
	return false
}

func (o orderRecord) wasRefunded() bool {
	return nonZero(o.RefundedAmount) || o.StatusID == statusRefunded || o.StatusID == statusPartiallyRefunded ||
		strings.Contains(strings.ToLower(o.PaymentStatus), "refunded")
}

func nonZero(number json.Number) bool { return strings.Trim(number.String(), "0.") != "" }

// total is the order's amount before store credit and gift certificates paid part of it. An answer
// without that field gives what is left to pay after them, so they are added back.
func (o orderRecord) total() (string, v1.SkippedRecordReason) {
	if o.GrossTotal.IncTax != "" {
		return amount(o.GrossTotal.IncTax)
	}
	sum, ok := new(big.Rat).SetString(o.TotalIncTax.String())
	if !ok {
		return "", invalid
	}
	for _, part := range []json.Number{o.StoreCredit, o.GiftCertificate} {
		if value, ok := new(big.Rat).SetString(part.String()); ok {
			sum.Add(sum, value)
		}
	}
	// BigCommerce writes its amounts with four decimals.
	return amount(json.Number(sum.FloatString(4)))
}

// amount is a decimal without trailing zeros, or the reason it cannot be reported.
func amount(number json.Number) (string, v1.SkippedRecordReason) {
	value := number.String()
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

func timestamp(value string) (time.Time, error) { return time.Parse(time.RFC1123Z, value) }

// normalized is a paid order with its lines and refunds as it stands now, or the reason the contract
// cannot have it.
func (o orderRecord) normalized(lines []lineRecord, refunds []refundRecord) (*v1.Order, v1.SkippedRecordReason) {
	created, createdErr := timestamp(o.DateCreated)
	modified, modifiedErr := timestamp(o.DateModified)
	if o.ID <= 0 || createdErr != nil || modifiedErr != nil || o.Currency == "" {
		return nil, invalid
	}
	if !currencyCode.MatchString(o.Currency) {
		return nil, unrepresentable
	}
	total, reason := o.total()
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		// BigCommerce does not say when an order was paid.
		ExternalId: strconv.FormatInt(o.ID, 10), OccurredAt: created.UTC().Format(time.RFC3339Nano),
		UpdatedAt: modified.UTC().Format(time.RFC3339Nano),
		Currency:  o.Currency, Total: total, Email: o.BillingAddress.Email,
	}
	if o.StatusID == statusCancelled {
		order.CancelledAt = order.UpdatedAt
	}
	for _, line := range lines {
		price := line.PriceExTax
		if o.PricesIncludeTax {
			price = line.PriceIncTax
		}
		unit, priceReason := amount(price)
		quantity, quantityReason := amount(line.Quantity)
		if priceReason != 0 || quantityReason != 0 || !nonZero(line.Quantity) {
			continue
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: optionalID(line.ProductID), VariantId: optionalID(line.VariantID),
			Name: line.Name, Sku: line.SKU, Quantity: quantity, UnitPrice: unit,
		})
	}
	slices.SortFunc(refunds, func(a, b refundRecord) int { return cmp.Compare(a.ID, b.ID) })
	for _, refund := range refunds {
		total, reason := refund.returned()
		made, err := time.Parse(time.RFC3339, refund.Created)
		if reason != 0 || err != nil || refund.ID <= 0 {
			return nil, cmp.Or(reason, invalid)
		}
		if total == "0" {
			continue
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{
			ExternalId: strconv.FormatInt(refund.ID, 10), OccurredAt: made.UTC().Format(time.RFC3339Nano), Total: total,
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

// readOrders reads the paid orders of a Backfill or of a period of changes, as they stand now, in the
// order of their ids from the one after the last read.
func (a *Adapter) readOrders(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	query := url.Values{"sort": {"id:asc"}, "limit": {strconv.Itoa(orderPageSize)}}
	var before time.Time
	if raw := window.GetOccurredBefore(); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return unsupported(), nil
		}
		before = parsed
		query.Set("max_date_created", before.UTC().Add(time.Second).Format(time.RFC3339))
	}
	switch {
	case window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "":
		from, until, ok := period(window)
		if !ok {
			return unsupported(), nil
		}
		query.Set("min_date_modified", from)
		query.Set("max_date_modified", until)
	case before.IsZero():
		return unsupported(), nil
	}
	var after int64
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 {
		var err error
		if after, err = strconv.ParseInt(string(checkpoint), 10, 64); err != nil || after <= 0 {
			return nil, errResponse
		}
		query.Set("min_id", strconv.FormatInt(after+1, 10))
	}
	var rows []orderRecord
	_, issue, err := a.call(ctx, s, http.MethodGet, "/v2/orders", query, nil, &rows)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{Complete: len(rows) < orderPageSize}
	var paid []orderRecord
	var refunded []string
	for _, row := range rows {
		// Another order of the rows would let some be skipped unnoticed.
		if row.ID <= after {
			return nil, errResponse
		}
		after = row.ID
		if !row.wasPaid() {
			continue
		}
		if created, err := timestamp(row.DateCreated); err == nil && !before.IsZero() && !created.Before(before) {
			continue
		}
		paid = append(paid, row)
		if row.wasRefunded() {
			refunded = append(refunded, strconv.FormatInt(row.ID, 10))
		}
	}
	refunds, noRefunds, issue, err := a.refunds(ctx, s, refunded)
	// One order gone takes the list of them all with it: each is then asked alone.
	gone := map[string]bool{}
	if noRefunds {
		refunds = map[int64][]refundRecord{}
		for _, id := range refunded {
			one, missing, issue, err := a.refunds(ctx, s, []string{id})
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.ReadImportPageResponse{Issue: issue}, err
			}
			gone[id] = missing
			maps.Copy(refunds, one)
		}
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	for _, row := range paid {
		// Deleted since the list was read.
		if gone[strconv.FormatInt(row.ID, 10)] {
			continue
		}
		lines, missing, issue, err := a.lines(ctx, s, row.ID)
		if missing {
			continue
		}
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		order, reason := row.normalized(lines, refunds[row.ID])
		if order == nil {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(row.ID, 10), Reason: reason},
			}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	if !out.Complete {
		out.Checkpoint = []byte(strconv.FormatInt(after, 10))
	}
	return out, nil
}

// lines reads the order's products, and tells whether the order is gone.
func (a *Adapter) lines(ctx context.Context, s store, order int64) ([]lineRecord, bool, v1.CheckIssue, error) {
	var all []lineRecord
	for page := 1; ; page++ {
		var rows []lineRecord
		query := url.Values{"limit": {strconv.Itoa(linePageSize)}, "page": {strconv.Itoa(page)}}
		status, issue, err := a.call(ctx, s, http.MethodGet, "/v2/orders/"+strconv.FormatInt(order, 10)+"/products", query, nil, &rows)
		if status == http.StatusNotFound {
			return nil, true, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, false, issue, err
		}
		all = append(all, rows...)
		if len(rows) < linePageSize {
			return all, false, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		// A store that ignores the page would be read until the time runs out.
		if page == 20 {
			return nil, false, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
		}
	}
}

// refunds reads the refunds of the orders, each with its own time, by the order's id, and tells
// whether they are gone.
func (a *Adapter) refunds(ctx context.Context, s store, orders []string) (map[int64][]refundRecord, bool, v1.CheckIssue, error) {
	all := make(map[int64][]refundRecord)
	if len(orders) == 0 {
		return all, false, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	seen := make(map[int64]bool)
	// The list does not say where it ends, so it is read until a page brings nothing new.
	for page := 1; ; page++ {
		var reply struct{ Data []refundRecord }
		query := url.Values{"order_id:in": {strings.Join(orders, ",")}, "page": {strconv.Itoa(page)}, "limit": {"50"}}
		status, issue, err := a.call(ctx, s, http.MethodGet, "/v3/orders/payment_actions/refunds", query, nil, &reply)
		if status == http.StatusNotFound {
			return nil, true, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, false, issue, err
		}
		fresh := false
		for _, refund := range reply.Data {
			if !seen[refund.ID] {
				seen[refund.ID], fresh = true, true
				all[refund.OrderID] = append(all[refund.OrderID], refund)
			}
		}
		if !fresh {
			return all, false, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := storeOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	switch req.GetStreamId() {
	case customersStream:
		return a.readCustomers(ctx, s, req)
	case ordersStream:
		return a.readOrders(ctx, s, req)
	default:
		return unsupported(), nil
	}
}

func unsupported() *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
