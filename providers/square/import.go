package square

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	customerPageSize = 100
	// An order takes reads of its payments and its buyer, so a page is small.
	orderPageSize = 20
	// The most locations one search of orders takes.
	searchLocations = 10
)

type customerRecord struct {
	ID          string
	Email       string `json:"email_address"`
	Phone       string `json:"phone_number"`
	FirstName   string `json:"given_name"`
	LastName    string `json:"family_name"`
	Preferences struct {
		Unsubscribed bool `json:"email_unsubscribed"`
	}
}

// customer reports the opt-out Square holds. It records no opt-in of the person's own.
func (r customerRecord) customer() *v1.Customer {
	customer := &v1.Customer{
		ExternalId: r.ID, Email: r.Email, Phone: phonenumber.Pick(r.Phone), FirstName: r.FirstName, LastName: r.LastName,
	}
	if r.Preferences.Unsubscribed {
		customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	}
	return customer
}

type customerPosition struct {
	Cursor string `json:"c,omitempty"`
}

type orderPosition struct {
	Locations []string `json:"l,omitempty"`
	Cursor    string   `json:"c,omitempty"`
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := sellerOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	if req.GetStreamId() != customersStream && req.GetStreamId() != ordersStream {
		return unsupported(), nil
	}
	if issue, err := a.bound(ctx, s, req.GetAccountId()); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if req.GetStreamId() == customersStream {
		return a.readCustomers(ctx, s, req)
	}
	return a.readOrders(ctx, s, req)
}

func unsupported() *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}

// period is the window's period of changes, a second wider on each side, as Square's bounds are not
// relied on to be inclusive.
func period(window *v1.ImportReadWindow) (map[string]string, bool) {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return nil, false
	}
	return map[string]string{
		"start_at": from.UTC().Truncate(time.Second).Add(-time.Second).Format(time.RFC3339),
		"end_at":   until.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339),
	}, true
}

// restart reads again from the position, without the cursor the service refused: a cursor lives five
// minutes.
func restart(position any) (*v1.ReadImportPageResponse, error) {
	checkpoint, err := json.Marshal(position)
	if err != nil {
		return nil, errResponse
	}
	return &v1.ReadImportPageResponse{Checkpoint: checkpoint}, nil
}

func (a *Adapter) readCustomers(ctx context.Context, s seller, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	var at customerPosition
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 && json.Unmarshal(checkpoint, &at) != nil {
		return nil, errResponse
	}
	var reply struct {
		Customers []customerRecord
		Cursor    string
	}
	var status int
	var issue v1.CheckIssue
	var err error
	window := req.GetWindow()
	if window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		updated, ok := period(window)
		if !ok {
			return unsupported(), nil
		}
		input := map[string]any{"limit": customerPageSize, "query": map[string]any{
			"filter": map[string]any{"updated_at": updated},
			"sort":   map[string]string{"field": "CREATED_AT", "order": "ASC"},
		}}
		if at.Cursor != "" {
			input["cursor"] = at.Cursor
		}
		status, issue, err = a.call(ctx, s, http.MethodPost, "/v2/customers/search", nil, input, &reply)
	} else {
		query := url.Values{"limit": {strconv.Itoa(customerPageSize)}, "sort_field": {"CREATED_AT"}}
		if at.Cursor != "" {
			query.Set("cursor", at.Cursor)
		}
		status, issue, err = a.call(ctx, s, http.MethodGet, "/v2/customers", query, nil, &reply)
	}
	if status == http.StatusBadRequest && at.Cursor != "" {
		return restart(customerPosition{})
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{Complete: reply.Cursor == ""}
	for _, row := range reply.Customers {
		if row.ID == "" {
			return nil, errResponse
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: row.customer()}})
	}
	if !out.Complete {
		if reply.Cursor == at.Cursor {
			return nil, errResponse
		}
		if out.Checkpoint, err = json.Marshal(customerPosition{Cursor: reply.Cursor}); err != nil {
			return nil, errResponse
		}
	}
	return out, nil
}

// readOrders searches the orders of ten locations at a time. A read of changes also reports the order
// a return or an exchange was made of, as a refund may change nothing of that order itself.
func (a *Adapter) readOrders(ctx context.Context, s seller, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	field, sortField := "created_at", "CREATED_AT"
	var times map[string]string
	var before time.Time
	if raw := window.GetOccurredBefore(); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return unsupported(), nil
		}
		before = parsed
		times = map[string]string{"end_at": before.UTC().Add(time.Second).Format(time.RFC3339)}
	}
	changes := window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
	if changes {
		updated, ok := period(window)
		if !ok {
			return unsupported(), nil
		}
		field, sortField, times = "updated_at", "UPDATED_AT", updated
	} else if before.IsZero() {
		return unsupported(), nil
	}
	var at orderPosition
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 && json.Unmarshal(checkpoint, &at) != nil {
		return nil, errResponse
	}
	all, issue, err := a.locations(ctx, s)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	// Without a cursor the position names the locations already read.
	chunk := at.Locations
	if at.Cursor == "" {
		if len(chunk) != 0 {
			last := chunk[len(chunk)-1]
			all = slices.DeleteFunc(slices.Clone(all), func(id string) bool { return id <= last })
		}
		chunk = all[:min(len(all), searchLocations)]
	}
	if len(chunk) == 0 {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	input := map[string]any{"location_ids": chunk, "limit": orderPageSize, "query": map[string]any{
		"filter": map[string]any{"date_time_filter": map[string]any{field: times}},
		"sort":   map[string]string{"sort_field": sortField, "sort_order": "ASC"},
	}}
	if at.Cursor != "" {
		input["cursor"] = at.Cursor
	}
	var reply struct {
		Orders []orderRecord
		Cursor string
	}
	status, issue, err := a.call(ctx, s, http.MethodPost, "/v2/orders/search", nil, input, &reply)
	if status == http.StatusBadRequest && at.Cursor != "" {
		// The locations before this chunk are done; this chunk is read from its start.
		done := slices.DeleteFunc(slices.Clone(all), func(id string) bool { return id >= chunk[0] })
		return restart(orderPosition{Locations: done})
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	buyers := map[string]string{}
	seen := map[string]bool{}
	for _, row := range reply.Orders {
		if row.ID == "" {
			return nil, errResponse
		}
		seen[row.ID] = true
		if created, err := time.Parse(time.RFC3339Nano, row.CreatedAt); err == nil && !changes && !created.Before(before) {
			continue
		}
		found, issue, err := a.report(ctx, s, row, buyers)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		out.Operations = appendOperation(out.Operations, row.ID, found)
	}
	if changes {
		for _, row := range reply.Orders {
			for _, id := range row.sources() {
				if seen[id] {
					continue
				}
				seen[id] = true
				source, gone, issue, err := a.order(ctx, s, id)
				if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
					return &v1.ReadImportPageResponse{Issue: issue}, err
				}
				if gone {
					continue
				}
				found, issue, err := a.report(ctx, s, source, buyers)
				if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
					return &v1.ReadImportPageResponse{Issue: issue}, err
				}
				out.Operations = appendOperation(out.Operations, id, found)
			}
		}
	}
	next := orderPosition{Locations: chunk, Cursor: reply.Cursor}
	if reply.Cursor == "" {
		out.Complete = len(all) == 0 || chunk[len(chunk)-1] >= all[len(all)-1]
		// Only the last location tells where the next chunk starts.
		next.Locations = chunk[len(chunk)-1:]
	} else if reply.Cursor == at.Cursor {
		return nil, errResponse
	}
	if !out.Complete {
		if out.Checkpoint, err = json.Marshal(next); err != nil {
			return nil, errResponse
		}
	}
	return out, nil
}

func appendOperation(operations []*v1.ImportOperation, id string, found finding) []*v1.ImportOperation {
	switch {
	case found.order != nil:
		return append(operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: found.order}},
		}})
	case found.skipped != 0:
		return append(operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
			Skipped: &v1.SkippedRecord{ExternalId: id, Reason: found.skipped},
		}})
	}
	return operations
}
