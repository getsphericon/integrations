package teachable

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	usersPageSize = 20
	// Each transaction takes reads of its user and of what was bought, so a page is small.
	transactionsPageSize = 10
	// The list of users takes a page number up to this many records, and a cursor past it.
	pageNumberLimit = 10000
)

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	// Neither list filters by the time of a change.
	if window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return unsupported(), nil
	}
	var before time.Time
	switch req.GetStreamId() {
	case usersStream:
	case transactionsStream:
		var ok bool
		if before, ok = moment(window.GetOccurredBefore()); !ok {
			return unsupported(), nil
		}
	default:
		return unsupported(), nil
	}
	key, ok := keyOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	owner, issue, err := a.bound(ctx, key, req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if req.GetStreamId() == usersStream {
		return a.readUsers(ctx, key, req.GetCheckpoint())
	}
	return a.readTransactions(ctx, key, owner, before, req.GetCheckpoint())
}

func unsupported() *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}

// readUsers reads one page of the users. The checkpoint is "p:" and the next page's number, or, past
// the records a number reaches, "a:" and the id of the last user read.
func (a *Adapter) readUsers(ctx context.Context, key string, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	number, after := 1, int64(0)
	if len(checkpoint) != 0 {
		mode, value, _ := strings.Cut(string(checkpoint), ":")
		parsed, err := strconv.ParseInt(value, 10, 64)
		switch {
		case err != nil || parsed <= 0:
			return nil, errResponse
		case mode == "p":
			number = int(parsed)
		case mode == "a":
			after = parsed
		default:
			return nil, errResponse
		}
	}
	query := url.Values{"per": {strconv.Itoa(usersPageSize)}}
	if after > 0 {
		query.Set("search_after", strconv.FormatInt(after, 10))
	} else {
		query.Set("page", strconv.Itoa(number))
	}
	var page userPage
	_, issue, err := a.get(ctx, key, "/v1/users", query, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{}
	var last int64
	for _, row := range page.Users {
		if row.ID <= 0 {
			return nil, errResponse
		}
		last = row.ID
		id := strconv.FormatInt(row.ID, 10)
		if row.Email == "" {
			out.Operations = append(out.Operations, skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID))
			continue
		}
		first, rest, _ := strings.Cut(strings.TrimSpace(row.Name), " ")
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: id, Email: row.Email, FirstName: first, LastName: strings.TrimSpace(rest),
		}}})
	}
	switch {
	case len(page.Users) == 0:
		out.Complete = true
	case after > 0:
		out.Complete = (page.Meta.HasMore != nil && !*page.Meta.HasMore) || (page.Meta.HasMore == nil && len(page.Users) < usersPageSize)
		// A cursor that does not move would be read until the time runs out.
		if !out.Complete && last <= after {
			return nil, errResponse
		}
		out.Checkpoint = []byte("a:" + strconv.FormatInt(last, 10))
	case number >= page.Meta.NumberOfPages:
		out.Complete = true
	case number*usersPageSize >= pageNumberLimit:
		out.Checkpoint = []byte("a:" + strconv.FormatInt(last, 10))
	default:
		out.Checkpoint = []byte("p:" + strconv.Itoa(number+1))
	}
	if out.Complete {
		out.Checkpoint = nil
	}
	return out, nil
}

// readTransactions reads one page of the paid transactions made before the backfill's end. The
// checkpoint is the number of the next page.
func (a *Adapter) readTransactions(ctx context.Context, key string, owner *user, before time.Time, checkpoint []byte) (*v1.ReadImportPageResponse, error) {
	number := 1
	if len(checkpoint) != 0 {
		var err error
		if number, err = strconv.Atoi(string(checkpoint)); err != nil || number <= 1 {
			return nil, errResponse
		}
	}
	var page transactionPage
	_, issue, err := a.get(ctx, key, "/v1/transactions", url.Values{
		"end": {before.Format(time.RFC3339)}, "page": {strconv.Itoa(number)}, "per": {strconv.Itoa(transactionsPageSize)},
	}, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{Complete: len(page.Transactions) == 0 || number >= page.Meta.NumberOfPages}
	if !out.Complete {
		out.Checkpoint = []byte(strconv.Itoa(number + 1))
	}
	read := a.catalog(key, owner)
	for _, row := range page.Transactions {
		// The list's end is inclusive and the backfill's is not.
		if at, ok := row.purchased(); !row.paid() || (ok && !at.Before(before)) {
			continue
		}
		id := strconv.FormatInt(row.ID, 10)
		// Nothing is read of one the contract cannot have.
		if reason := row.unfit(); reason != 0 {
			out.Operations = append(out.Operations, skipped(id, reason))
			continue
		}
		var buyer *user
		if row.UserID > 0 {
			var issue v1.CheckIssue
			buyer, issue, err = read.user(ctx, row.UserID)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.ReadImportPageResponse{Issue: issue}, err
			}
		}
		if buyer == nil || buyer.Email == "" {
			out.Operations = append(out.Operations, skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID))
			continue
		}
		order, issue, err := read.order(ctx, row, buyer)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{
			Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}},
		}})
	}
	return out, nil
}

func skipped(id string, reason v1.SkippedRecordReason) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: id, Reason: reason}}}
}
