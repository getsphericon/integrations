package typeform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const responsesPageSize = 100

// position is where an import stands: the form being read, and the oldest response read of it.
type position struct {
	Form   string `json:"f"`
	Before string `json:"b,omitempty"`
}

// ReadImportPage reads the completed responses of the named forms, one form after another and newest
// first. A past response carries no consent. One no event can be made of is named as skipped.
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
		(json.Unmarshal(req.GetCheckpoint(), &at) != nil || !slices.Contains(forms, at.Form) ||
			(at.Before != "" && !responseToken.MatchString(at.Before))) {
		return nil, errResponse
	}
	query := url.Values{"page_size": {strconv.Itoa(responsesPageSize)}}
	if at.Before != "" {
		query.Set("before", at.Before)
	}
	var end time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339, bound)
		if err != nil {
			return nil, errResponse
		}
		// The bound is applied to what is read: Typeform's until is inclusive, and the caller's bound is not.
		end = parsed
	}
	form, status, issue, err := a.form(ctx, acc, at.Form)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: ofForm(status, issue)}, err
	}
	// The documentation does not say how an empty list is answered, so the total is required instead.
	var page struct {
		Total *int `json:"total_items" exchange:"required"`
		Items []response
	}
	status, issue, err = a.call(ctx, acc, http.MethodGet, "/forms/"+at.Form+"/responses?"+query.Encode(), nil, &page)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: ofForm(status, issue)}, err
	}
	reply := &v1.ReadImportPageResponse{}
	for _, item := range page.Items {
		if !responseToken.MatchString(item.Token) {
			return nil, errResponse
		}
		item.Form = at.Form
		if submitted, err := time.Parse(time.RFC3339, item.Submitted); err == nil && !end.IsZero() && !submitted.Before(end) {
			continue
		}
		kept, _, skipped := item.read(form.Fields)
		if skipped != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: item.Token, Reason: skipped},
			}})
			continue
		}
		track, err := kept.track(strings.TrimSpace(form.Title), form.Fields, nil)
		if err != nil {
			return nil, err
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
	}
	next := position{Form: at.Form}
	if len(page.Items) == responsesPageSize {
		next.Before = page.Items[len(page.Items)-1].Token
	} else if i := slices.Index(forms, at.Form); i+1 < len(forms) {
		next.Form = forms[i+1]
	} else {
		reply.Complete = true
		return reply, nil
	}
	if reply.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
