package woocommerce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
)

const (
	// pageSize is below the API's 100: a member's own server builds every row.
	pageSize = 50
	// An order with refunds takes a read of its own, so a page of orders is smaller, to stay within the
	// time a page may take.
	orderPageSize = 25
	// WooCommerce's _gmt fields and the dates_are_gmt bounds carry no zone.
	gmtLayout = "2006-01-02T15:04:05"
)

// position is where a read of rows in the order of their ids stands: the offset of the next page and
// the last id read. The API pages by offset only, so a row deleted or leaving the period moves the
// later ones back. Each page therefore starts no further than the last row read, and a page that
// starts past it is read again from further back. A page can also hold fewer rows than asked, as
// WooCommerce leaves out those it cannot show after paging, so only the total says where the list ends.
type position struct {
	Offset int   `json:"o"`
	After  int64 `json:"a"`
}

type record interface{ recordID() int64 }

type customerRecord struct {
	ID        int64
	Email     string
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Billing   struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Phone     string
	}
}

func (c customerRecord) recordID() int64 { return c.ID }

// readRows reads the page at the checkpoint and returns the rows not read before.
func readRows[T record](ctx context.Context, a *Adapter, s store, path string, size int, query url.Values, checkpoint []byte) ([]T, *v1.ReadImportPageResponse, error) {
	var at position
	if len(checkpoint) != 0 && (json.Unmarshal(checkpoint, &at) != nil || at.Offset < 0 || at.After < 0) {
		return nil, nil, errResponse
	}
	query.Set("orderby", "id")
	query.Set("order", "asc")
	query.Set("per_page", strconv.Itoa(size))
	if at.Offset > 0 {
		query.Set("offset", strconv.Itoa(at.Offset))
	}
	var rows []T
	reply, err := a.call(ctx, s, http.MethodGet, path, query, nil, &rows)
	if err != nil {
		return nil, nil, err
	}
	if issue := reply.Issue; issue != nil {
		return nil, &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	for i, row := range rows {
		// Another order, from a plugin, would let rows be skipped unnoticed.
		if row.recordID() <= 0 || (i > 0 && row.recordID() <= rows[i-1].recordID()) {
			return nil, nil, errResponse
		}
	}
	out := &v1.ReadImportPageResponse{}
	var fresh []T
	switch {
	case at.Offset > 0 && (len(rows) == 0 || rows[0].recordID() > at.After):
		at.Offset = max(0, at.Offset-(size-1))
	default:
		if total(reply) < 0 {
			return nil, nil, errResponse
		}
		fresh = lo.Filter(rows, func(row T, _ int) bool { return row.recordID() > at.After })
		complete := at.Offset+size >= total(reply)
		// A store or a cache that ignores the offset answers the same rows again, and a page left
		// with nothing new before the end would be asked for again for ever.
		if len(fresh) == 0 && (!complete || (at.Offset > 0 && len(rows) == size)) {
			return nil, nil, errResponse
		}
		if complete {
			out.Complete = true
			return fresh, out, nil
		}
		// By the rows received, not those asked for: the last one received is then on the next page.
		at.Offset += len(rows) - 1
		at.After = rows[len(rows)-1].recordID()
	}
	if out.Checkpoint, err = json.Marshal(at); err != nil {
		return nil, nil, errResponse
	}
	return fresh, out, nil
}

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

func (a *Adapter) readCustomers(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return unsupported(), nil
	}
	query := url.Values{"_fields": {"id,email,first_name,last_name,billing"}}
	rows, out, err := readRows[customerRecord](ctx, a, s, "/customers", pageSize, query, req.GetCheckpoint())
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		customer := &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.Email, Phone: phonenumber.Pick(row.Billing.Phone),
			FirstName: row.FirstName, LastName: row.LastName,
		}
		if customer.FirstName == "" && customer.LastName == "" {
			customer.FirstName, customer.LastName = row.Billing.FirstName, row.Billing.LastName
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}

// readOrders reads the paid orders of a Backfill or of a period of changes, as they stand now.
func (a *Adapter) readOrders(ctx context.Context, s store, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	query := url.Values{"status": {"any"}, "dates_are_gmt": {"true"}, "_fields": {orderFields}}
	var before time.Time
	if raw := window.GetOccurredBefore(); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return unsupported(), nil
		}
		// An order is created no later than it is paid, so this bound leaves none out.
		before = parsed
		query.Set("before", roundUp(before))
	}
	switch {
	case window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "":
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return unsupported(), nil
		}
		// modified_after leaves its own second out, and the period includes its first one.
		query.Set("modified_after", from.UTC().Truncate(time.Second).Add(-time.Second).Format(gmtLayout))
		query.Set("modified_before", roundUp(until))
	case before.IsZero():
		return unsupported(), nil
	}
	rows, out, err := readRows[orderRecord](ctx, a, s, "/orders", orderPageSize, query, req.GetCheckpoint())
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !row.wasPaid() {
			continue
		}
		order, at, reason := row.normalized()
		switch {
		case order == nil:
			out.Operations = append(out.Operations, skippedOrder(row.ID, reason))
		case before.IsZero() || at.Before(before):
			if len(order.Refunds) != 0 {
				issue, reason, err := a.dateRefunds(ctx, s, order)
				if err != nil || issue != nil {
					return &v1.ReadImportPageResponse{Issue: issue}, err
				}
				if reason != 0 {
					out.Operations = append(out.Operations, skippedOrder(row.ID, reason))
					continue
				}
			}
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
				Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
			}})
		}
	}
	return out, nil
}

func skippedOrder(id int64, reason v1.SkippedRecordReason) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
		Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(id, 10), Reason: reason},
	}}
}

// dateRefunds gives each refund of the order the time the store made it, which an order does not list.
// A refund the store no longer has keeps the order's time.
func (a *Adapter) dateRefunds(ctx context.Context, s store, order *v1.Order) (*v1.Issue, v1.SkippedRecordReason, error) {
	dates := make(map[string]string)
	// The store lists ten refunds unless asked for more.
	for page, read := 1, 0; ; page++ {
		var refunds []struct {
			ID             int64
			DateCreatedGMT string `json:"date_created_gmt"`
		}
		query := url.Values{"_fields": {"id,date_created_gmt"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		reply, err := a.call(ctx, s, http.MethodGet, "/orders/"+order.GetExternalId()+"/refunds", query, nil, &refunds)
		if issue := reply.Issue; err != nil || issue != nil {
			return issue, 0, err
		}
		for _, refund := range refunds {
			dates[strconv.FormatInt(refund.ID, 10)] = refund.DateCreatedGMT
		}
		if read += len(refunds); len(refunds) == 0 || read >= total(reply) {
			break
		}
	}
	for _, refund := range order.Refunds {
		date, listed := dates[refund.ExternalId]
		if !listed {
			continue
		}
		made, err := time.Parse(gmtLayout, date)
		if err != nil {
			return nil, invalid, nil
		}
		refund.OccurredAt = made.Format(time.RFC3339Nano)
	}
	return nil, 0, nil
}

func roundUp(at time.Time) string {
	return at.UTC().Add(time.Second - time.Nanosecond).Truncate(time.Second).Format(gmtLayout)
}
