package typeform

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	// formsTime leaves the rest of the call's time for the answer to a caller far away.
	formsTime = 10 * time.Second
	// throttlePause is waited out before a throttled read of a form is tried again: Typeform takes two
	// requests a second.
	throttlePause = 500 * time.Millisecond
)

type choice struct{ Label string }

// field is a question as the form's definition has it, in the Forms API and in a webhook.
type field struct {
	ID       string
	Title    string
	Type     string
	Subfield string `json:"subfield_key"`
	// A webhook lists the choices beside the title, the Forms API among the properties.
	Choices    []choice
	Properties struct {
		Choices []choice
		Fields  []field
	}
	Validations struct{ Required *bool }
}

type definition struct {
	ID     string
	Title  string
	Fields []field
}

// flatten lists the questions with those of the groups among them.
func flatten(fields []field) []field {
	var all []field
	for _, f := range fields {
		all = append(all, f)
		all = append(all, flatten(f.Properties.Fields)...)
	}
	return all
}

// label is the text beside the box of a checkbox question.
func (f field) label() string {
	choices := f.Choices
	if len(choices) == 0 {
		choices = f.Properties.Choices
	}
	if len(choices) != 1 {
		return ""
	}
	return choices[0].Label
}

// wording is what a person is asked by a question that takes a yes or a no, empty for any other
// question and for one whose text differs from person to person.
func wording(kind, title, label string) string {
	title, label = strings.TrimSpace(title), strings.TrimSpace(label)
	var text string
	switch {
	case kind == "legal", kind == "yes_no":
		text = title
	case kind == "checkbox" && label == "":
	case kind == "checkbox" && (title == "" || title == label):
		text = label
	case kind == "checkbox":
		text = title + "\n" + label
	}
	if strings.Contains(text, "{{") {
		return ""
	}
	return text
}

// required reports a question as required unless its definition says otherwise: an answer everyone
// must give is no choice.
func (f field) required() bool { return f.Validations.Required == nil || *f.Validations.Required }

func consentQuestions(fields []field) []*v1.ConsentQuestion {
	var questions []*v1.ConsentQuestion
	seen := map[string]bool{}
	for _, f := range flatten(fields) {
		text := wording(f.Type, f.Title, f.label())
		if text == "" || f.ID == "" || len(f.ID) > integrations.MaxConsentID || seen[f.ID] || len(questions) == integrations.MaxConsentQuestions {
			continue
		}
		seen[f.ID] = true
		questions = append(questions, &v1.ConsentQuestion{Id: f.ID, Wording: text, Required: f.required()})
	}
	return questions
}

func (a *Adapter) form(ctx context.Context, acc account, id string) (definition, int, v1.CheckIssue, error) {
	var form definition
	status, issue, err := a.call(ctx, acc, http.MethodGet, "/forms/"+id, nil, &form)
	return form, status, issue, err
}

// ListConsentForms reads the forms of the account that have a question taking a yes or a no.
func (a *Adapter) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ListConsentFormsResponse{Issue: issue}, nil
	}
	started := time.Now()
	forms, issue, err := a.forms(ctx, acc)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ListConsentFormsResponse{Issue: issue}, err
	}
	reply := &v1.ListConsentFormsResponse{}
	for i := 0; i < len(forms); {
		if time.Since(started) >= formsTime || len(reply.Forms) == integrations.MaxConsentForms {
			reply.Incomplete = true
			break
		}
		form, status, issue, err := a.form(ctx, acc, forms[i].ID)
		if err != nil {
			return nil, err
		}
		switch {
		case issue == v1.CheckIssue_CHECK_ISSUE_THROTTLED:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(throttlePause):
			}
			continue
		// A form deleted since it was listed is left out.
		case status == http.StatusNotFound:
		case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
			return &v1.ListConsentFormsResponse{Issue: issue}, nil
		default:
			if questions := consentQuestions(form.Fields); len(questions) != 0 {
				id := forms[i].ID
				reply.Forms = append(reply.Forms, &v1.ConsentForm{Id: id, DisplayName: cmp.Or(strings.TrimSpace(form.Title), id), Questions: questions})
			}
		}
		i++
	}
	return reply, nil
}
