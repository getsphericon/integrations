package retailcrm

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"time"

	// The account's time zone must be known where the system has no zone database.
	_ "time/tzdata"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// The API takes pages of 20, 50 and 100. Orders carry their lines, so their pages are smaller, to
	// stay within the size of an import page.
	customerPageSize = 100
	orderPageSize    = 50
	// Times come and go without a zone, in the account's own.
	timeLayout = "2006-01-02 15:04:05"
	dateLayout = "2006-01-02"
)

// position is where a read stands: in a full read the next page and how many records the list had, in a
// read of changes the last history record read.
type position struct {
	Page  int   `json:"p,omitempty"`
	Total int   `json:"t,omitempty"`
	Since int64 `json:"s,omitempty"`
}

type pagination struct {
	TotalCount     int
	TotalPageCount int
}

type record interface{ recordID() int64 }

// listReply is a page of orders or of customers.
type listReply[T record] struct {
	Pagination *pagination
	Orders     []T
	Customers  []T
}

func (r listReply[T]) rows() []T {
	return append(r.Orders, r.Customers...)
}

type historyEntry struct {
	ID        int64
	CreatedAt string
	Order     *struct{ ID int64 }
	Customer  *struct{ ID int64 }
}

// reader is one read of a stream in the account's time zone.
type reader struct {
	a    *Adapter
	acc  account
	zone *time.Location
}

func (r reader) parse(value string) (time.Time, error) {
	return time.ParseInLocation(timeLayout, value, r.zone)
}

// readFull reads a page of the whole list. The API pages by number only, so a record removed during the
// read moves later ones back: when the list has grown shorter, the read steps back by as many pages as
// the removed records fill.
func readFull[T record](ctx context.Context, r reader, path string, size int, query url.Values, at position) ([]T, *v1.ReadImportPageResponse, error) {
	page := max(at.Page, 1)
	query.Set("limit", strconv.Itoa(size))
	query.Set("page", strconv.Itoa(page))
	var reply listReply[T]
	issue, err := r.a.call(ctx, r.acc, path, query, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if reply.Pagination == nil {
		return nil, nil, errResponse
	}
	rows := reply.rows()
	out := &v1.ReadImportPageResponse{}
	next := position{Page: page + 1, Total: reply.Pagination.TotalCount}
	switch {
	case page > 1 && reply.Pagination.TotalCount < at.Total:
		removed := at.Total - reply.Pagination.TotalCount
		next.Page, rows = max(1, page-(removed+size-1)/size), nil
	case page >= reply.Pagination.TotalPageCount:
		out.Complete = true
		return rows, out, nil
	}
	if out.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, nil, errResponse
	}
	return rows, out, nil
}

// readChanged reads a page of the history of the period, and the records it names as they stand now,
// each with the time of its last change on the page. A record removed since is not listed.
func readChanged[T record](ctx context.Context, r reader, path string, size int, from, until time.Time, at position) ([]T, map[int64]time.Time, *v1.ReadImportPageResponse, error) {
	// The bounds have whole seconds: the period is widened to them.
	end := until.Add(time.Second - time.Nanosecond).Truncate(time.Second)
	// The history is read since a time or since a record, so only the first page names the period.
	query := url.Values{"limit": {strconv.Itoa(size)}}
	if at.Since > 0 {
		query.Set("filter[sinceId]", strconv.FormatInt(at.Since, 10))
	} else {
		query.Set("filter[startDate]", from.In(r.zone).Format(timeLayout))
		query.Set("filter[endDate]", end.In(r.zone).Format(timeLayout))
	}
	var history struct {
		Pagination *pagination
		History    []historyEntry
	}
	issue, err := r.a.call(ctx, r.acc, path+"/history", query, &history)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, nil, &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if history.Pagination == nil || (len(history.History) == 0 && history.Pagination.TotalPageCount > 1) {
		return nil, nil, nil, errResponse
	}
	out := &v1.ReadImportPageResponse{}
	changed := make(map[int64]time.Time)
	var ids []int64
	last := at.Since
	for _, entry := range history.History {
		// The record the read stands at may come again.
		if at.Since > 0 && entry.ID == at.Since {
			continue
		}
		made, err := r.parse(entry.CreatedAt)
		if err != nil || entry.ID <= last {
			return nil, nil, nil, errResponse
		}
		last = entry.ID
		if made.After(end) {
			out.Complete = true
			break
		}
		subject := entry.Order
		if path == "/customers" {
			subject = entry.Customer
		}
		if subject == nil || subject.ID <= 0 {
			continue
		}
		if _, seen := changed[subject.ID]; !seen {
			ids = append(ids, subject.ID)
		}
		if made.After(changed[subject.ID]) {
			changed[subject.ID] = made
		}
	}
	if history.Pagination.TotalPageCount <= 1 {
		out.Complete = true
	}
	if !out.Complete {
		// A page with nothing new would be asked for again for ever.
		if last == at.Since {
			return nil, nil, nil, errResponse
		}
		if out.Checkpoint, err = json.Marshal(position{Since: last}); err != nil {
			return nil, nil, nil, errResponse
		}
	}
	if len(ids) == 0 {
		return nil, changed, out, nil
	}
	list := url.Values{"limit": {strconv.Itoa(size)}}
	slices.Sort(ids)
	for _, id := range ids {
		list.Add("filter[ids][]", strconv.FormatInt(id, 10))
	}
	var reply listReply[T]
	issue, err = r.a.call(ctx, r.acc, path, list, &reply)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, nil, &v1.ReadImportPageResponse{Issue: issue}, err
	}
	rows := reply.rows()
	// A store that ignores the filter would answer with other records.
	if slices.ContainsFunc(rows, func(row T) bool { _, asked := changed[row.recordID()]; return !asked }) {
		return nil, nil, nil, errResponse
	}
	return rows, changed, out, nil
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	unsupported := &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
	stream := req.GetStreamId()
	if stream != customersStream && stream != ordersStream {
		return unsupported, nil
	}
	window := req.GetWindow()
	var from, until, before time.Time
	var fromErr, untilErr, beforeErr error
	changes := window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
	if changes {
		from, fromErr = time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr = time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return unsupported, nil
		}
	}
	if stream == ordersStream {
		if raw := window.GetOccurredBefore(); raw != "" {
			before, beforeErr = time.Parse(time.RFC3339Nano, raw)
		}
		if beforeErr != nil || (before.IsZero() && !changes) {
			return unsupported, nil
		}
	}
	var at position
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 &&
		(json.Unmarshal(checkpoint, &at) != nil || at.Page < 0 || at.Since < 0) {
		return nil, errResponse
	}
	var settings struct {
		Settings struct{ Timezone struct{ Value string } }
	}
	issue, err := a.call(ctx, acc, "/settings", nil, &settings)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	name := settings.Settings.Timezone.Value
	zone, err := time.LoadLocation(name)
	// An empty name would read as UTC.
	if err != nil || name == "" || name == "Local" {
		return nil, errResponse
	}
	r := reader{a: a, acc: acc, zone: zone}
	if stream == customersStream {
		return r.readCustomers(ctx, changes, from, until, at)
	}
	return r.readOrders(ctx, changes, from, until, before, at)
}

type customerRecord struct {
	ID        int64
	Email     string
	FirstName string
	LastName  string
	Phones    []struct{ Number string }
	// When the person unsubscribed from email.
	EmailMarketingUnsubscribedAt string
}

func (c customerRecord) recordID() int64 { return c.ID }

func (r reader) readCustomers(ctx context.Context, changes bool, from, until time.Time, at position) (*v1.ReadImportPageResponse, error) {
	var rows []customerRecord
	var out *v1.ReadImportPageResponse
	var err error
	if changes {
		rows, _, out, err = readChanged[customerRecord](ctx, r, "/customers", customerPageSize, from, until, at)
	} else {
		rows, out, err = readFull[customerRecord](ctx, r, "/customers", customerPageSize, url.Values{}, at)
	}
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.ID <= 0 {
			return nil, errResponse
		}
		var numbers []string
		for _, phone := range row.Phones {
			numbers = append(numbers, phone.Number)
		}
		customer := &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.Email, Phone: phonenumber.Pick(numbers...),
			FirstName: row.FirstName, LastName: row.LastName,
		}
		// A subscription's flag can be set by the system itself, so only the unsubscribe is reported.
		if row.EmailMarketingUnsubscribedAt != "" && row.Email != "" {
			customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
			if at, err := r.parse(row.EmailMarketingUnsubscribedAt); err == nil {
				customer.EmailSubscription.RecordedAt = timestamppb.New(at)
			}
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}

// readOrders reads the paid orders of a Backfill or of a period of changes, as they stand now.
func (r reader) readOrders(ctx context.Context, changes bool, from, until, before time.Time, at position) (*v1.ReadImportPageResponse, error) {
	var rows []orderRecord
	var changed map[int64]time.Time
	var out *v1.ReadImportPageResponse
	var err error
	if changes {
		rows, changed, out, err = readChanged[orderRecord](ctx, r, "/orders", orderPageSize, from, until, at)
	} else {
		// The filter takes a date, so a day is added to leave none out: the exact time is compared below.
		query := url.Values{"filter[fullPaidAtTo]": {before.Add(24 * time.Hour).In(r.zone).Format(dateLayout)}}
		rows, out, err = readFull[orderRecord](ctx, r, "/orders", orderPageSize, query, at)
	}
	if err != nil {
		return nil, err
	}
	// An order cancelled and refunded is no longer fully paid, and the payment returned says it was. Only
	// a read of changes comes after an order that was reported.
	rows = slices.DeleteFunc(rows, func(row orderRecord) bool {
		return row.FullPaidAt == "" && (!changes || row.returnedAt() == "")
	})
	if len(rows) == 0 {
		return out, nil
	}
	books, issue, err := r.books(ctx, rows)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	paid := slices.DeleteFunc(rows, func(row orderRecord) bool { return row.FullPaidAt == "" && books.groups[row.Status] != cancelled })
	for _, row := range paid {
		order, paidAt, reason := r.normalized(row, books, changed[row.ID])
		switch {
		case order == nil:
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(row.ID, 10), Reason: reason},
			}})
		case before.IsZero() || paidAt.Before(before):
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
				Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
			}})
		}
	}
	return out, nil
}
