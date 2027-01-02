package webflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
)

// maxQueued bounds the forms a checkpoint names ahead, within its size.
const maxQueued = 100

// position is where an import stands: the form being read, how many of its submissions are, and the
// forms after it, so that their list is not read again for every page. More says that others follow.
type position struct {
	Form   string   `json:"f"`
	Offset int      `json:"o,omitempty"`
	Queue  []string `json:"q,omitempty"`
	More   bool     `json:"m,omitempty"`
}

// following is the position at the first of the forms after the given id, none after the last one. The
// forms are in the order of their ids, so one deleted since gives way to the next.
func following(forms []form, id string) (position, form, bool) {
	i := slices.IndexFunc(forms, func(f form) bool { return f.ID > id })
	if i < 0 {
		return position{}, form{}, false
	}
	at, rest := position{Form: forms[i].ID}, forms[i+1:]
	at.Queue = lo.Map(rest[:min(len(rest), maxQueued)], func(f form, _ int) string { return f.ID })
	at.More = len(rest) > maxQueued
	return at, forms[i], true
}

// current is the form a page is read of, with the position in it. It is not found once every form is
// read.
func (a *Adapter) current(ctx context.Context, token, site string, at position) (position, form, bool, *v1.Issue, error) {
	if at.Form != "" {
		var found form
		status, issue, err := a.call(ctx, token, http.MethodGet, "/forms/"+at.Form, nil, &found)
		gone := status == http.StatusNotFound || (issue == nil && found.Site != "" && found.Site != site)
		if !gone {
			found.ID = at.Form
			return at, found, true, issue, err
		}
	}
	// The list is of the connected site: a token of another one is refused here.
	forms, issue, err := a.forms(ctx, token, site)
	if err != nil || issue != nil {
		return at, form{}, false, issue, err
	}
	next, found, ok := following(forms, at.Form)
	return next, found, ok, issue, nil
}

// ReadImportPage reads the submissions of the site's forms, one form after another, so that each is
// read with the fields of its form. Those of a deleted form are not read. One no event can be made of is
// named as skipped.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	token, issue := access(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	var at position
	if len(req.GetCheckpoint()) != 0 &&
		(json.Unmarshal(req.GetCheckpoint(), &at) != nil || !objectID.MatchString(at.Form) || at.Offset < 0 ||
			slices.ContainsFunc(at.Queue, func(id string) bool { return !objectID.MatchString(id) })) {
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
	at, current, found, issue, err := a.current(ctx, token, req.GetAccount().GetId(), at)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if !found {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	var page struct {
		Submissions []struct {
			ID        string
			Submitted string                     `json:"dateSubmitted"`
			Response  map[string]json.RawMessage `json:"formResponse"`
		} `json:"formSubmissions"`
		// The documentation makes the list optional and the pagination required.
		Pagination *struct{ Total int } `exchange:"required"`
	}
	query := url.Values{"limit": {strconv.Itoa(pageSize)}, "offset": {strconv.Itoa(at.Offset)}}
	status, issue, err := a.site(ctx, token, req.GetAccount().GetId(), http.MethodGet,
		"/forms/"+current.ID+"/submissions?"+query.Encode(), nil, &page)
	// The form was just listed: a 404 is its own, deleted meanwhile.
	if status != http.StatusNotFound && (err != nil || issue != nil) {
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
	next := at
	next.Offset += len(page.Submissions)
	if len(page.Submissions) < pageSize {
		switch {
		case len(at.Queue) != 0:
			next = position{Form: at.Queue[0], Queue: at.Queue[1:], More: at.More}
		case at.More:
			forms, issue, err := a.forms(ctx, token, req.GetAccount().GetId())
			if err != nil || issue != nil {
				return &v1.ReadImportPageResponse{Issue: issue}, err
			}
			var ok bool
			if next, _, ok = following(forms, at.Form); !ok {
				reply.Complete = true
				return reply, nil
			}
		default:
			reply.Complete = true
			return reply, nil
		}
	}
	if reply.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
