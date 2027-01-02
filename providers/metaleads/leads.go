package metaleads

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// formsTime leaves the rest of the call's time for the answer to a caller far away.
	formsTime  = 10 * time.Second
	formFields = "id,name,status,questions{key,type},legal_content{custom_disclaimer{checkboxes{key,text,is_required,is_checked_by_default}}}"
	leadFields = "id,created_time,form_id,field_data,custom_disclaimer_responses"
	adFields   = ",ad_id,ad_name,campaign_id,campaign_name,platform,is_organic"
	timeLayout = "2006-01-02T15:04:05-0700"
)

type checkbox struct {
	Key        string
	Text       string
	Required   *bool `json:"is_required"`
	Prechecked *bool `json:"is_checked_by_default"`
}

type form struct {
	ID        string `exchange:"required"`
	Name      string
	Status    string
	Questions []struct{ Key, Type string }
	Legal     struct {
		Disclaimer struct{ Checkboxes []checkbox } `json:"custom_disclaimer"`
	} `json:"legal_content"`
}

// consentQuestions are the checkboxes of the form that a person ticks themselves: one ticked from
// the start, or not known to be empty then, says nothing of them.
func (f form) consentQuestions() []*v1.ConsentQuestion {
	var questions []*v1.ConsentQuestion
	seen := map[string]bool{}
	for _, box := range f.Legal.Disclaimer.Checkboxes {
		if box.Prechecked == nil || *box.Prechecked || box.Key == "" || len(box.Key) > integrations.MaxConsentID ||
			seen[box.Key] || strings.TrimSpace(box.Text) == "" || len(questions) == integrations.MaxConsentQuestions {
			continue
		}
		seen[box.Key] = true
		// Meta requires a checkbox unless the form says otherwise.
		questions = append(questions, &v1.ConsentQuestion{Id: box.Key, Wording: box.Text, Required: box.Required == nil || *box.Required})
	}
	return questions
}

func (f form) name() string { return cmp.Or(strings.TrimSpace(f.Name), f.ID) }

// ListConsentForms reads the Page's active forms that have a consent checkbox.
func (a *Adapter) ListConsentForms(ctx context.Context, req *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	p, answer, err := a.page(ctx, req.GetAccount().GetId(), req.GetAccount().GetCredentials().GetValues()[tokenSetting])
	if err != nil || !answer.ok() {
		return &v1.ListConsentFormsResponse{Issue: answer.issue()}, err
	}
	reply := &v1.ListConsentFormsResponse{}
	params := url.Values{"fields": {formFields}, "limit": {"100"}}
	seen, started := map[string]bool{}, time.Now()
	for time.Since(started) < formsTime {
		var list struct {
			Data   []form `exchange:"required"`
			Paging struct {
				Next    string
				Cursors struct{ After string }
			}
		}
		answer, err := a.call(ctx, p.Token, http.MethodGet, "/"+p.ID+"/leadgen_forms", params, &list)
		if err != nil || !answer.ok() {
			return &v1.ListConsentFormsResponse{Issue: answer.issue()}, err
		}
		for _, f := range list.Data {
			questions := f.consentQuestions()
			// A form added meanwhile moves the others, so one can come twice.
			if f.Status != "ACTIVE" || len(questions) == 0 || !objectID.MatchString(f.ID) || seen[f.ID] {
				continue
			}
			if len(reply.Forms) == integrations.MaxConsentForms {
				reply.Incomplete = true
				return reply, nil
			}
			seen[f.ID] = true
			reply.Forms = append(reply.Forms, &v1.ConsentForm{Id: f.ID, DisplayName: f.name(), Questions: questions})
		}
		// The link to the next page carries the token, so only its cursor is taken.
		if list.Paging.Next == "" || list.Paging.Cursors.After == "" {
			return reply, nil
		}
		params.Set("after", list.Paging.Cursors.After)
	}
	reply.Incomplete = true
	return reply, nil
}

type lead struct {
	ID      string
	Created string `json:"created_time"`
	Form    string `json:"form_id"`
	Answers []struct {
		Name   string
		Values []string
	} `json:"field_data"`
	Disclaimers []struct {
		Key     string          `json:"checkbox_key"`
		Checked json.RawMessage `json:"is_checked"`
	} `json:"custom_disclaimer_responses"`
	AdID         string `json:"ad_id"`
	AdName       string `json:"ad_name"`
	CampaignID   string `json:"campaign_id"`
	CampaignName string `json:"campaign_name"`
	Platform     string
	Organic      json.RawMessage `json:"is_organic"`
}

// set reads a flag Meta writes as a boolean, a number or a string.
func set(raw json.RawMessage) bool {
	value := strings.Trim(string(raw), `"`)
	return value == "1" || value == "true"
}

// lead reads the lead, without its ad when the token may not see the ads.
func (a *Adapter) lead(ctx context.Context, token, id string) (l lead, answer failure, err error) {
	for _, fields := range []string{leadFields + adFields, leadFields} {
		l = lead{}
		answer, err = a.call(ctx, token, http.MethodGet, "/"+id, url.Values{"fields": {fields}}, &l)
		if err != nil || (answer.issue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED && answer.code != 100) {
			break
		}
	}
	return l, answer, err
}

// The questions about who the person is, by Meta's type of the question or by the name of its answer.
var personalQuestions = map[string]string{
	"EMAIL": "email", "WORK_EMAIL": "workEmail", "FULL_NAME": "fullName", "FIRST_NAME": "firstName", "LAST_NAME": "lastName",
	"PHONE": "phone", "PHONE_NUMBER": "phone", "WORK_PHONE_NUMBER": "workPhone",
}

// ResolveNotification reads the lead and the form it answered. The person is named by email alone:
// an id of Meta's is of the lead, not of the person.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	pageID, leadID, ok := strings.Cut(req.GetReference().GetId(), "/")
	if req.GetReference().GetKind() != leadKind || !ok || !objectID.MatchString(leadID) {
		return nil, errResponse
	}
	if pageID != req.GetAccount().GetId() {
		return skipped("the lead is of another Page"), nil
	}
	p, answer, err := a.page(ctx, pageID, req.GetAccount().GetCredentials().GetValues()[tokenSetting])
	if err != nil {
		return nil, err
	}
	if !answer.ok() {
		return unread(answer.issue()), nil
	}
	// Meta says of a lead it fails to load for a while the same as of one that is gone, so neither is
	// settled here: the caller retries, then keeps it as failed.
	l, answer, err := a.lead(ctx, p.Token, leadID)
	switch {
	case err != nil:
		return nil, err
	case answer.issue().GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case !answer.ok():
		return unread(answer.issue()), nil
	}
	created, err := time.Parse(timeLayout, l.Created)
	if err != nil {
		return nil, errResponse
	}
	var f form
	if objectID.MatchString(l.Form) {
		answer, err := a.call(ctx, p.Token, http.MethodGet, "/"+l.Form, url.Values{"fields": {formFields}}, &f)
		if err != nil {
			return nil, err
		}
		// Without its form a lead would lose the person's consent, and a form is archived, never deleted.
		if !answer.ok() {
			return unread(answer.issue()), nil
		}
	}
	traits, answers := l.sort(f)
	email := traits["email"]
	if email == "" {
		return skipped("the lead has no email address"), nil
	}
	properties := map[string]any{"leadId": leadID}
	if len(l.Organic) != 0 {
		properties["organic"] = set(l.Organic)
	}
	maps.Copy(properties, lo.OmitByValues(map[string]any{
		"formId": l.Form, "formName": f.Name, "adId": l.AdID, "adName": l.AdName,
		"campaignId": l.CampaignID, "campaignName": l.CampaignName, "platform": l.Platform,
	}, []any{""}))
	if len(answers) != 0 {
		properties["answers"] = answers
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	id, at := "lead:"+leadID, timestamppb.New(created)
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Lead Form Submitted", PropertiesJson: recorded, ConsentSubmission: l.consent(f, p.Name),
			}},
		},
	), nil
}

// sort parts who the person is from what else they answered.
func (l lead) sort(f form) (traits, answers map[string]string) {
	types := map[string]string{}
	for _, question := range f.Questions {
		types[question.Key] = question.Type
	}
	traits, answers = map[string]string{}, map[string]string{}
	for _, field := range l.Answers {
		value := strings.TrimSpace(strings.Join(field.Values, ", "))
		if value == "" {
			continue
		}
		if trait := personalQuestions[cmp.Or(types[field.Name], strings.ToUpper(field.Name))]; trait != "" {
			traits[trait] = value
		} else {
			answers[field.Name] = value
		}
	}
	for trait, work := range map[string]string{"email": "workEmail", "phone": "workPhone"} {
		if value := cmp.Or(traits[trait], traits[work]); value != "" {
			traits[trait] = value
		}
		delete(traits, work)
	}
	if phone := traits["phone"]; phone != "" {
		traits["phone"] = phonenumber.Pick(phone)
	}
	if full := traits["fullName"]; full != "" && traits["firstName"] == "" && traits["lastName"] == "" {
		first, last, _ := strings.Cut(full, " ")
		traits["firstName"] = first
		if last = strings.TrimSpace(last); last != "" {
			traits["lastName"] = last
		}
	}
	delete(traits, "fullName")
	return traits, answers
}

func (l lead) consent(f form, brand string) *v1.ConsentSubmission {
	ticked := map[string]bool{}
	for _, response := range l.Disclaimers {
		ticked[response.Key] = set(response.Checked)
	}
	submission := &v1.ConsentSubmission{FormId: f.ID, FormName: f.name()}
	submission.Answers = lo.Map(f.consentQuestions(), func(question *v1.ConsentQuestion, _ int) *v1.ConsentAnswer {
		return &v1.ConsentAnswer{
			QuestionId: question.GetId(), Ticked: ticked[question.GetId()], Wording: question.GetWording(),
			Required: question.GetRequired(), Brand: brand,
		}
	})
	if len(submission.Answers) == 0 {
		return nil
	}
	return submission
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func unread(issue *v1.Issue) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: issue}
}

func skipped(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
