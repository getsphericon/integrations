package magento

import (
	"context"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
)

const (
	customerPageSize = 50
	orderPageSize    = 25
	// A value of a date with a space or colons cannot be signed (see filter). MySQL reads this form.
	timeValue = "20060102150405"
	// Magento writes its times in UTC without a zone.
	timeLayout = "2006-01-02 15:04:05"
)

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := storeOf(req.GetAccount().GetCredentials().GetValues())
	// The credentials must be of the connected store.
	if !ok || s.address != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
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
	return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}

// period is the filters of the window's period of changes, or none when it names none.
func period(window *v1.ImportReadWindow) ([][]filter, bool) {
	if window.GetUpdatedFrom() == "" && window.GetUpdatedUntil() == "" {
		return nil, true
	}
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return nil, false
	}
	return [][]filter{
		{{"updated_at", "gteq", from.UTC().Truncate(time.Second).Format(timeValue)}},
		{{"updated_at", "lt", roundUp(until)}},
	}, true
}

func roundUp(at time.Time) string {
	return at.UTC().Add(time.Second - time.Nanosecond).Truncate(time.Second).Format(timeValue)
}

// page is a search result. Total counts the rows of all pages.
type page[T any] struct {
	Items      []T `json:"items" exchange:"required"`
	TotalCount int `json:"total_count"`
}

type row interface{ id() int64 }

// readRows reads the rows after the last one read, by their ids, so that rows deleted or leaving the
// period during the read move no unread one. Magento answers a page past the end with the last one,
// so the offset is never used.
func readRows[T row](ctx context.Context, a *Adapter, s store, resource string, size int, groups [][]filter, checkpoint []byte) ([]T, *v1.ReadImportPageResponse, error) {
	var after int64
	if len(checkpoint) != 0 {
		var err error
		if after, err = strconv.ParseInt(string(checkpoint), 10, 64); err != nil || after <= 0 {
			return nil, nil, errResponse
		}
		groups = append(slices.Clone(groups), []filter{{"entity_id", "gt", strconv.FormatInt(after, 10)}})
	}
	var result page[T]
	issue, err := a.search(ctx, s, resource, criteria{groups: groups, size: size}, &result)
	if err != nil || issue != nil {
		return nil, &v1.ReadImportPageResponse{Issue: issue}, err
	}
	for _, r := range result.Items {
		// Another order of the rows would let some be skipped unnoticed.
		if r.id() <= after {
			return nil, nil, errResponse
		}
		after = r.id()
	}
	out := &v1.ReadImportPageResponse{Complete: len(result.Items) == 0 || len(result.Items) >= result.TotalCount}
	if !out.Complete {
		out.Checkpoint = []byte(strconv.FormatInt(after, 10))
	}
	return result.Items, out, nil
}

type customerRecord struct {
	ID        int64 `json:"id"`
	Email     string
	FirstName string
	LastName  string
	Addresses []struct {
		Telephone      string
		DefaultBilling bool `json:"default_billing"`
	}
	Extension struct {
		IsSubscribed bool `json:"is_subscribed"`
	} `json:"extension_attributes"`
}

func (c customerRecord) id() int64 { return c.ID }

func (a *Adapter) readCustomers(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	groups, ok := period(req.GetWindow())
	if !ok {
		return unsupported(), nil
	}
	rows, out, err := readRows[customerRecord](ctx, a, s, customersPath, customerPageSize, groups, req.GetCheckpoint())
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		var billing, other []string
		for _, address := range r.Addresses {
			if address.DefaultBilling {
				billing = append(billing, address.Telephone)
			} else {
				other = append(other, address.Telephone)
			}
		}
		customer := &v1.Customer{
			ExternalId: strconv.FormatInt(r.ID, 10), Email: r.Email, Phone: phonenumber.Pick(append(billing, other...)...),
			FirstName: r.FirstName, LastName: r.LastName,
		}
		// Magento says false both of one who unsubscribed and of one who never subscribed.
		if r.Extension.IsSubscribed {
			customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}

// readOrders reads the paid orders of a Backfill or of a period of changes, as they stand now.
func (a *Adapter) readOrders(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	groups, ok := period(window)
	if !ok {
		return unsupported(), nil
	}
	var before time.Time
	if raw := window.GetOccurredBefore(); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return unsupported(), nil
		}
		before = parsed
		groups = append(groups, []filter{{"created_at", "lt", roundUp(before)}})
	}
	if len(groups) == 0 {
		return unsupported(), nil
	}
	rows, out, err := readRows[orderRecord](ctx, a, s, ordersPath, orderPageSize, groups, req.GetCheckpoint())
	if err != nil {
		return nil, err
	}
	var paid []orderRecord
	var refunded []int64
	for _, r := range rows {
		if !r.wasPaid() {
			continue
		}
		if created, err := time.Parse(timeLayout, r.CreatedAt); err == nil && !before.IsZero() && !created.Before(before) {
			continue
		}
		paid = append(paid, r)
		if positive(r.TotalRefunded) {
			refunded = append(refunded, r.EntityID)
		}
	}
	memos, issue, err := a.creditMemos(ctx, s, refunded)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	for _, r := range paid {
		order, reason := r.normalized(memos[r.EntityID])
		if order == nil {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(r.EntityID, 10), Reason: reason},
			}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	return out, nil
}

// creditMemos reads the refunds of the orders, each with its own time, by the order's id.
func (a *Adapter) creditMemos(ctx context.Context, s store, orders []int64) (map[int64][]creditMemo, *v1.Issue, error) {
	all := make(map[int64][]creditMemo)
	// Ten ids at most: with more, Magento's versions sort the signed parameters differently.
	for chunk := range slices.Chunk(orders, 10) {
		anyOf := lo.Map(chunk, func(id int64, _ int) filter { return filter{"order_id", "eq", strconv.FormatInt(id, 10)} })
		var after int64
		for {
			groups := [][]filter{anyOf}
			if after > 0 {
				groups = append(groups, []filter{{"entity_id", "gt", strconv.FormatInt(after, 10)}})
			}
			var result page[creditMemo]
			issue, err := a.search(ctx, s, creditMemosPath, criteria{groups: groups, size: 100}, &result)
			if err != nil || issue != nil {
				return nil, issue, err
			}
			for _, memo := range result.Items {
				if memo.EntityID <= after {
					return nil, nil, errResponse
				}
				after = memo.EntityID
				all[memo.OrderID] = append(all[memo.OrderID], memo)
			}
			if len(result.Items) == 0 || len(result.Items) >= result.TotalCount {
				break
			}
		}
	}
	return all, nil, nil
}
