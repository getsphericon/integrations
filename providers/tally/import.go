package tally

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

// position is where an import stands: the page of the form to read next. End bounds every page of an
// import given no window, so that responses submitted meanwhile do not move the pages.
type position struct {
	Form string `json:"f"`
	Page int    `json:"p"`
	End  string `json:"e,omitempty"`
}

// definition is a form with its blocks, of which the choices of its questions are read.
type definition struct {
	ID     string `exchange:"required"`
	Name   string
	Blocks []struct {
		UUID    string
		Payload struct {
			Text  json.RawMessage
			Other bool `json:"isOtherOption"`
		}
	}
}

// options name each choice by its block and by its text, since Tally documents neither as what a
// past answer holds. The choice a person types their own answer into is left out.
func (d definition) options() map[string]string {
	options := map[string]string{}
	for _, block := range d.Blocks {
		var text string
		if block.Payload.Other || json.Unmarshal(block.Payload.Text, &text) != nil || text == "" {
			continue
		}
		options[block.UUID], options[text] = text, text
	}
	return options
}

// paged is what every page of a list has. The documentation does not say how an empty list is answered, so
// this is required instead.
type paged struct {
	More *bool `json:"hasMore" exchange:"required"`
}

type submissions struct {
	paged
	Questions []struct {
		ID      string
		Type    string
		Title   string
		Deleted bool `json:"isDeleted"`
	}
	Submissions []struct {
		ID        string
		Completed *bool  `json:"isCompleted"`
		Submitted string `json:"submittedAt"`
		Responses []struct {
			Question string `json:"questionId"`
			Answer   json.RawMessage
		}
	}
}

// kind is the type of a question by the name a webhook gives it. The API names a choice question
// after its choices.
func kind(name string) string {
	name = strings.TrimSuffix(name, "_OPTION")
	if name == "CHECKBOX" {
		return "CHECKBOXES"
	}
	return name
}

// wholeSecond is the first whole second not before t: Tally does not say that it takes a fraction,
// and what it answers past the bound is cut here.
func wholeSecond(t time.Time) time.Time {
	if whole := t.Truncate(time.Second); !whole.Equal(t) {
		return whole.Add(time.Second).UTC()
	}
	return t.UTC()
}

// ReadImportPage reads the completed responses of the named forms, one form after another. A past
// response carries no consent. One no event can be made of is named as skipped.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	refuse := func(issue *v1.Issue) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if key == "" {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	forms := formIDs(req.GetParameters()[formsParameter])
	if len(forms) == 0 {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	at := position{Form: forms[0], Page: 1}
	if len(req.GetCheckpoint()) != 0 &&
		(json.Unmarshal(req.GetCheckpoint(), &at) != nil || !slices.Contains(forms, at.Form) || at.Page < 1) {
		return nil, errResponse
	}
	bound := req.GetWindow().GetOccurredBefore()
	if bound == "" {
		if at.End == "" {
			at.End = time.Now().UTC().Format(time.RFC3339)
		}
		bound = at.End
	}
	// The bound is applied to what is read too: Tally's endDate is inclusive, and this one is not.
	end, err := time.Parse(time.RFC3339, bound)
	if err != nil {
		return nil, errResponse
	}
	var form definition
	status, issue, err := a.call(ctx, key, http.MethodGet, "/forms/"+at.Form, nil, &form)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: ofForm(status, issue)}, err
	}
	query := url.Values{
		"filter": {"completed"}, "limit": {strconv.Itoa(responsesPageSize)}, "page": {strconv.Itoa(at.Page)},
		"endDate": {wholeSecond(end).Format(time.RFC3339)},
	}
	var page submissions
	status, issue, err = a.call(ctx, key, http.MethodGet, "/forms/"+at.Form+"/submissions?"+query.Encode(), nil, &page)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: ofForm(status, issue)}, err
	}
	options := form.options()
	reply := &v1.ReadImportPageResponse{}
	for _, item := range page.Submissions {
		if !submissionID.MatchString(item.ID) {
			return nil, errResponse
		}
		if item.Completed != nil && !*item.Completed {
			continue
		}
		if submitted, err := time.Parse(time.RFC3339, item.Submitted); err == nil && !submitted.Before(end) {
			continue
		}
		answers := map[string]json.RawMessage{}
		for _, given := range item.Responses {
			answers[given.Question] = given.Answer
		}
		sent := response{form: at.Form, title: form.Name, id: item.ID, submitted: item.Submitted}
		for _, question := range page.Questions {
			answer, answered := answers[question.ID]
			// A question since deleted counts only for a response that answers it.
			if question.Deleted && !answered {
				continue
			}
			sent.fields = append(sent.fields, field{id: question.ID, title: question.Title, kind: kind(question.Type), value: answer, options: options})
		}
		kept, _, skipped := sent.read()
		if skipped != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: item.ID, Reason: skipped},
			}})
			continue
		}
		track, err := sent.track(kept)
		if err != nil {
			return nil, err
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
	}
	next := position{Form: at.Form, Page: at.Page + 1, End: at.End}
	if !*page.More || len(page.Submissions) == 0 {
		i := slices.Index(forms, at.Form)
		if i+1 == len(forms) {
			reply.Complete = true
			return reply, nil
		}
		next.Form, next.Page = forms[i+1], 1
	}
	if reply.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return reply, nil
}
