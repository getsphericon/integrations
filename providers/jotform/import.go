package jotform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	pageSize = 100
	// maxPageBytes ends a page of long answers early, under the bound of a reply.
	maxPageBytes = 1 << 20
)

// position is where an import stands: the form being read, and how many of its submissions are.
type position struct {
	Form   string `json:"f"`
	Offset int    `json:"o,omitempty"`
}

// ReadImportPage reads the submissions of the named forms, one form after another. One no event can be
// made of is named as skipped.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	refuse := func(issue *v1.Issue) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	acc, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return refuse(issue)
	}
	forms := formIDs(req.GetParameters()[formsParameter])
	if len(forms) == 0 {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	at := position{Form: forms[0]}
	if len(req.GetCheckpoint()) != 0 &&
		(json.Unmarshal(req.GetCheckpoint(), &at) != nil || !slices.Contains(forms, at.Form) || at.Offset < 0) {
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
	failed := func(status int, issue *v1.Issue) (*v1.ReadImportPageResponse, error) {
		issue, err := a.formIssue(ctx, acc, req.GetAccount().GetId(), status, issue)
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	form, status, issue, err := a.form(ctx, acc, req.GetAccount().GetId(), at.Form)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return failed(status, issue)
	}
	questions, status, issue, err := a.questions(ctx, acc, at.Form)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return failed(status, issue)
	}
	var page []submission
	query := url.Values{"limit": {strconv.Itoa(pageSize)}, "offset": {strconv.Itoa(at.Offset)}, "orderby": {"created_at"}}
	status, issue, err = a.call(ctx, acc, http.MethodGet, "/form/"+at.Form+"/submissions?"+query.Encode(), nil, &page)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return failed(status, issue)
	}
	// A null is no list, and would read as the end of the form.
	if page == nil {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}, nil
	}
	reply := &v1.ReadImportPageResponse{}
	read, size := 0, 0
	for _, item := range page {
		if size >= maxPageBytes {
			break
		}
		read++
		if !objectID.MatchString(item.ID) {
			return nil, errResponse
		}
		if item.Status == deleted {
			continue
		}
		item.Form = at.Form
		kept, _, skipped := item.read(questions)
		if !end.IsZero() && !kept.at.IsZero() && !kept.at.Before(end) {
			continue
		}
		if skipped != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: item.ID, Reason: skipped},
			}})
			continue
		}
		track, err := item.track(kept, form.Title, acc.reported(questions))
		if err != nil {
			return nil, err
		}
		size += proto.Size(track)
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
	}
	next := position{Form: at.Form, Offset: at.Offset + read}
	if len(page) < pageSize && read == len(page) {
		i := slices.Index(forms, at.Form)
		if i+1 == len(forms) {
			reply.Complete = true
			return reply, nil
		}
		next = position{Form: forms[i+1]}
	}
	if reply.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
