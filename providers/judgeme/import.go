package judgeme

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const reviewsPageSize = 100

// position is where an import stands. End bounds every page of an import given no window.
type position struct {
	Page int    `json:"p"`
	End  string `json:"e,omitempty"`
}

type reviewPage struct {
	PerPage int      `json:"per_page"`
	Reviews []review `json:"reviews"`
}

// ReadImportPage reads the reviews of the shop, published or not. The list takes no date, so the
// bound is applied to what is read. A review added meanwhile moves the others toward the later pages
// or follows them, so none is passed over, whichever end the list starts at.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, issue := boundShop(req.GetCredentials(), req.GetAccountId())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	at := position{Page: 1}
	if len(req.GetCheckpoint()) != 0 && (json.Unmarshal(req.GetCheckpoint(), &at) != nil || at.Page < 1) {
		return nil, errResponse
	}
	bound := req.GetWindow().GetOccurredBefore()
	if bound == "" {
		if at.End == "" {
			at.End = time.Now().UTC().Format(time.RFC3339)
		}
		bound = at.End
	}
	end, err := time.Parse(time.RFC3339, bound)
	if err != nil {
		return nil, errResponse
	}
	query := url.Values{"per_page": {strconv.Itoa(reviewsPageSize)}, "page": {strconv.Itoa(at.Page)}}
	var page reviewPage
	_, issue, err = a.call(ctx, s, http.MethodGet, "/reviews", query, nil, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	reply := &v1.ReadImportPageResponse{}
	for _, item := range page.Reviews {
		if item.ID <= 0 {
			return nil, errResponse
		}
		if created, err := time.Parse(time.RFC3339, item.Created); err == nil && !created.Before(end) {
			continue
		}
		// What is not the reviewer's own act is no record of theirs, so it is not named as skipped.
		if item.notTheirs() != "" {
			continue
		}
		events, reason, err := item.events()
		if err != nil {
			return nil, err
		}
		if reason != "" {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: strconv.FormatInt(item.ID, 10), Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
			}})
			continue
		}
		// The event is the last of the two, and an import carries no claim of its own.
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: events[len(events)-1]}})
	}
	// The answer says the page size Judge.me applied, which may be smaller than the one asked for.
	size := reviewsPageSize
	if page.PerPage > 0 {
		size = page.PerPage
	}
	if len(page.Reviews) < size {
		reply.Complete = true
		return reply, nil
	}
	if reply.Checkpoint, err = json.Marshal(position{Page: at.Page + 1, End: at.End}); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
