package webflow

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// position is where an import stands: the form being read, and how many of its submissions are.
type position struct {
	Form   string `json:"f"`
	Offset int    `json:"o,omitempty"`
}

// ReadImportPage reads the submissions of the site's forms, one form after another, so that each is
// read with the fields of its form. Those of a deleted form are not read. One no event can be made of is
// named as skipped.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	token, issue := access(req.GetCredentials(), req.GetAccountId())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	var at position
	if len(req.GetCheckpoint()) != 0 &&
		(json.Unmarshal(req.GetCheckpoint(), &at) != nil || !objectID.MatchString(at.Form) || at.Offset < 0) {
		return nil, errResponse
	}
	var end time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339, bound)
		if err != nil {
			return nil, errResponse
		}
		end = parsed
	}
	forms, issue, err := a.forms(ctx, token, req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	// The forms are in the order of their ids, so one deleted since gives way to the next.
	i := slices.IndexFunc(forms, func(f form) bool { return f.ID >= at.Form })
	if i < 0 {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	current := forms[i]
	if current.ID != at.Form {
		at = position{Form: current.ID}
	}
	var page struct {
		Submissions []struct {
			ID        string
			Submitted string                     `json:"dateSubmitted"`
			Response  map[string]json.RawMessage `json:"formResponse"`
		} `json:"formSubmissions"`
	}
	status, issue, err := a.site(ctx, token, req.GetAccountId(), http.MethodGet,
		"/forms/"+current.ID+"/submissions?limit="+strconv.Itoa(pageSize)+"&offset="+strconv.Itoa(at.Offset), nil, &page)
	// The form was just listed: a 404 is its own, deleted meanwhile.
	if status != http.StatusNotFound && (err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED) {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	reply := &v1.ReadImportPageResponse{}
	for _, item := range page.Submissions {
		if !objectID.MatchString(item.ID) {
			return nil, errResponse
		}
		if submitted, err := time.Parse(time.RFC3339, item.Submitted); err == nil && !end.IsZero() && !submitted.Before(end) {
			continue
		}
		kept, _, skipped := read(item.ID, current.ID, current.Element, item.Submitted, item.Response)
		if skipped == v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED && !kept.emailField(current) {
			skipped = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
		}
		if skipped != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: item.ID, Reason: skipped},
			}})
			continue
		}
		track, err := kept.track(current)
		if err != nil {
			return nil, err
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
	}
	next := position{Form: current.ID, Offset: at.Offset + len(page.Submissions)}
	if len(page.Submissions) < pageSize {
		if i+1 == len(forms) {
			reply.Complete = true
			return reply, nil
		}
		next = position{Form: forms[i+1].ID}
	}
	if reply.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
