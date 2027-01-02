package insales

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	pageSize = 50
	// The form of a time the service documents for updated_since.
	sinceLayout = "2006-01-02 15:04:05.999999999 -07:00"
)

// position is the last record read, by the two keys the service lists changes by.
type position struct {
	Updated string `json:"u"`
	ID      int64  `json:"i"`
}

type record interface{ key() (int64, string) }

type clientRecord struct {
	ID        int64
	Email     string
	Phone     string
	Name      string
	Surname   string
	Type      string
	UpdatedAt string `json:"updated_at"`
}

func (c clientRecord) key() (int64, string) { return c.ID, c.UpdatedAt }

// readChanged reads the next records after the checkpoint in the order of their time of change and
// then their id, as InSales documents for reading changes, from the given time and until the given one,
// which is zero when the read has no end. Each page is the first one of a filter that moves, so a record
// changed or removed during the read moves no other past it.
func readChanged[T record](ctx context.Context, a *Adapter, s shop, path string, from, until time.Time, checkpoint []byte) ([]T, *v1.ReadImportPageResponse, error) {
	at, after := position{}, from
	if len(checkpoint) != 0 {
		var err error
		if json.Unmarshal(checkpoint, &at) != nil || at.ID <= 0 {
			return nil, nil, errResponse
		}
		if after, err = time.Parse(time.RFC3339Nano, at.Updated); err != nil {
			return nil, nil, errResponse
		}
	}
	query := url.Values{"per_page": {strconv.Itoa(pageSize)}, "updated_since": {after.UTC().Format(sinceLayout)}}
	if at.ID > 0 {
		query.Set("from_id", strconv.FormatInt(at.ID, 10))
	}
	var rows []T
	_, issue, err := a.call(ctx, s, http.MethodGet, path, query, nil, &rows)
	if err != nil || issue != nil {
		return nil, &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	// Only an empty page ends the list: the service may give fewer rows than asked.
	if len(rows) == 0 {
		out.Complete = true
		return nil, out, nil
	}
	var fresh []T
	var last time.Time
	var lastID int64
	advanced := false
	for _, row := range rows {
		id, raw := row.key()
		updated, err := time.Parse(time.RFC3339Nano, raw)
		// Another order would let records be skipped unnoticed.
		if err != nil || id <= 0 || updated.Before(last) || (updated.Equal(last) && id <= lastID) {
			return nil, nil, errResponse
		}
		last, lastID = updated, id
		if updated.Before(after) || (updated.Equal(after) && id <= at.ID) {
			continue
		}
		if !until.IsZero() && !updated.Before(until) {
			out.Complete = true
			return fresh, out, nil
		}
		fresh = append(fresh, row)
		at, advanced = position{Updated: raw, ID: id}, true
	}
	if !advanced {
		// A full page with nothing new would be asked for again for ever.
		if len(rows) >= pageSize {
			return nil, nil, errResponse
		}
		out.Complete = true
		return nil, out, nil
	}
	if out.Checkpoint, err = json.Marshal(at); err != nil {
		return nil, nil, errResponse
	}
	return fresh, out, nil
}

// period is the window's period of changes, if it names one.
func period(window *v1.ImportReadWindow) (from, until time.Time, named, ok bool) {
	if window.GetUpdatedFrom() == "" && window.GetUpdatedUntil() == "" {
		return from, until, false, true
	}
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	return from, until, true, fromErr == nil && untilErr == nil && from.Before(until)
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, issue := shopOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	// The credentials must be of the connected store.
	if s.host != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	unsupported := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
	from, until, named, ok := period(req.GetWindow())
	if !ok {
		return unsupported, nil
	}
	if !named {
		// The order of changes is given only to a read since a time.
		from = time.Unix(0, 0)
	}
	switch req.GetStreamId() {
	case customersStream:
		return a.readCustomers(ctx, s, from, until, req.GetCheckpoint())
	case ordersStream:
		var before time.Time
		if raw := req.GetWindow().GetOccurredBefore(); raw != "" {
			parsed, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return unsupported, nil
			}
			before = parsed
		} else if !named {
			return unsupported, nil
		}
		return a.readOrders(ctx, s, from, until, before, req.GetCheckpoint())
	default:
		return unsupported, nil
	}
}

func (a *Adapter) readCustomers(ctx context.Context, s shop, from, until time.Time, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	rows, out, err := readChanged[clientRecord](ctx, a, s, "/admin/clients.json", from, until, checkpoint)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		// No subscription is reported: the service subscribes a new client unless told otherwise.
		customer := &v1.Customer{ExternalId: strconv.FormatInt(row.ID, 10), Email: row.Email, Phone: phonenumber.PickRegional(row.Phone)}
		// The name of a legal entity is not a person's.
		if row.Type != "Client::Juridical" {
			customer.FirstName, customer.LastName = row.Name, row.Surname
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}

// readOrders reads the paid orders of a Backfill or of a period of changes, as they stand now.
func (a *Adapter) readOrders(ctx context.Context, s shop, from, until, before time.Time, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	rows, out, err := readChanged[orderRecord](ctx, a, s, "/admin/orders.json", from, until, checkpoint)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !row.wasPaid() {
			continue
		}
		order, paid, reason := row.normalized()
		switch {
		case order == nil:
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(row.ID, 10), Reason: reason},
			}})
		case before.IsZero() || paid.Before(before):
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
				Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
			}})
		}
	}
	return out, nil
}
