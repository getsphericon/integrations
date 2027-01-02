package retailcrm

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
)

const (
	// cancelled is the code of the system group of cancelled statuses, which an account cannot edit.
	cancelled = "cancel"
	// returned is the status of a payment given back.
	returned = "returned"
)

var (
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

type orderRecord struct {
	ID              int64
	CreatedAt       string
	StatusUpdatedAt string
	// When the payments first covered the order's total.
	FullPaidAt string
	Status     string
	Site       string
	Currency   string
	TotalSumm  json.Number
	Email      string
	Customer   struct{ Email string }
	// An object by id, or an empty array when there are none.
	Payments json.RawMessage
	Items    []struct {
		Quantity     json.Number
		InitialPrice json.Number
		IsCanceled   bool
		Offer        struct {
			ID          int64
			Name        string
			DisplayName string
		}
	}
}

func (o orderRecord) recordID() int64 { return o.ID }

// books are the reference books an order is read with: the group of each status and the currency of
// each store.
type books struct {
	groups     map[string]string
	currencies map[string]string
}

func (r reader) books(ctx context.Context, orders []orderRecord) (books, *v1.Issue, error) {
	var b books
	var statuses struct {
		Statuses map[string]struct{ Group string } `exchange:"required"`
	}
	issue, err := r.a.call(ctx, r.acc, "/reference/statuses", nil, &statuses)
	if err != nil || issue != nil {
		return b, issue, err
	}
	b.groups = lo.MapValues(statuses.Statuses, func(status struct{ Group string }, _ string) string { return status.Group })
	// An order usually names its currency.
	if !slices.ContainsFunc(orders, func(o orderRecord) bool { return o.Currency == "" }) {
		return b, issue, nil
	}
	var sites struct {
		Sites map[string]struct{ Currency string } `exchange:"required"`
	}
	issue, err = r.a.call(ctx, r.acc, "/reference/sites", nil, &sites)
	if err != nil || issue != nil {
		return b, issue, err
	}
	b.currencies = lo.MapValues(sites.Sites, func(site struct{ Currency string }, _ string) string { return site.Currency })
	return b, issue, nil
}

// payment is a payment of an order.
type payment struct {
	Status string
	PaidAt string
}

func (o orderRecord) payments() map[string]payment {
	var payments map[string]payment
	// No payments come as an array.
	_ = json.Unmarshal(o.Payments, &payments)
	return payments
}

// returnedAt is when the first of the order's payments that were returned was paid, empty with none.
func (o orderRecord) returnedAt() string {
	var first string
	for _, p := range o.payments() {
		// Times of one form sort as text.
		if p.Status == returned && p.PaidAt != "" && (first == "" || p.PaidAt < first) {
			first = p.PaidAt
		}
	}
	return first
}

// latest is the last time the order itself names, and the time of its last change in the history when
// that was read: an order has no time of change of its own.
func (r reader) latest(o orderRecord, changed time.Time) time.Time {
	now := time.Now()
	if changed.After(now) {
		changed = time.Time{}
	}
	// The date of another payment may be one expected.
	for _, value := range []string{o.CreatedAt, o.StatusUpdatedAt, o.FullPaidAt, o.returnedAt()} {
		if at, err := r.parse(value); err == nil && at.After(changed) && !at.After(now) {
			changed = at
		}
	}
	return changed
}

// normalized is a paid order as it stands now with the time it was paid, or the reason the contract
// cannot have it. The API states no refunded amount.
func (r reader) normalized(o orderRecord, b books, changed time.Time) (*v1.Order, time.Time, v1.SkippedRecordReason) {
	skip := func(reason v1.SkippedRecordReason) (*v1.Order, time.Time, v1.SkippedRecordReason) {
		return nil, time.Time{}, reason
	}
	const invalid = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	paidAt := o.FullPaidAt
	if paidAt == "" {
		paidAt = o.returnedAt()
	}
	paid, err := r.parse(paidAt)
	currency := o.Currency
	if currency == "" {
		currency = b.currencies[o.Site]
	}
	currency = strings.ToUpper(currency)
	// The code of the rouble before 1998 is still in use.
	if currency == "RUR" {
		currency = "RUB"
	}
	total := o.TotalSumm.String()
	if err != nil || o.ID <= 0 || currency == "" || total == "" {
		return skip(invalid)
	}
	if !currencyCode.MatchString(currency) || (strings.HasPrefix(total, "-") && money.MatchString(total[1:])) {
		return skip(v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE)
	}
	if !money.MatchString(total) {
		return skip(invalid)
	}
	updated := r.latest(o, changed)
	if updated.IsZero() {
		return skip(invalid)
	}
	email := o.Email
	if email == "" {
		email = o.Customer.Email
	}
	order := &v1.Order{
		ExternalId: strconv.FormatInt(o.ID, 10), OccurredAt: paid.Format(time.RFC3339),
		UpdatedAt: updated.Format(time.RFC3339), Currency: currency, Total: total, Email: email,
	}
	if b.groups[o.Status] == cancelled {
		order.CancelledAt = order.UpdatedAt
		if at, err := r.parse(o.StatusUpdatedAt); err == nil {
			order.CancelledAt = at.Format(time.RFC3339)
		}
	}
	for _, item := range o.Items {
		quantity, price := item.Quantity.String(), item.InitialPrice.String()
		if item.IsCanceled || !money.MatchString(quantity) || strings.Trim(quantity, "0.") == "" || !money.MatchString(price) {
			continue
		}
		line := &v1.OrderLine{Name: item.Offer.DisplayName, Quantity: quantity, UnitPrice: price}
		if line.Name == "" {
			line.Name = item.Offer.Name
		}
		if item.Offer.ID > 0 {
			line.VariantId = strconv.FormatInt(item.Offer.ID, 10)
		}
		order.Lines = append(order.Lines, line)
	}
	return order, paid, 0
}
