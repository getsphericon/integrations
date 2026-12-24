package typeform

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	action = "Form Submitted"

	maxAnswers = 50
	maxKey     = 100
	maxValue   = 200
	maxEmail   = 254
	maxName    = 64
	maxPhone   = 32
	// maxReference is what the contract keeps of a Notification reference's id.
	maxReference = 512
)

var responseToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type answer struct {
	Type    string
	Text    string
	Email   string
	Date    string
	Phone   string `json:"phone_number"`
	Boolean *bool
	Number  json.Number
	Choice  *choice
	// Choices is an object of labels for a question that takes several, and a list for a checkbox.
	Choices json.RawMessage
	Field   struct{ ID, Type string }
}

func (a answer) labels() []string {
	var several struct{ Labels []string }
	if json.Unmarshal(a.Choices, &several) == nil {
		return several.Labels
	}
	var list []choice
	if json.Unmarshal(a.Choices, &list) != nil {
		return nil
	}
	var labels []string
	for _, c := range list {
		labels = append(labels, c.Label)
	}
	return labels
}

// value is the answer as a property, nil for free text, a file, a payment and whatever else has no
// bound of its own.
func (a answer) value() any {
	switch {
	case a.Type == "boolean" && a.Boolean != nil:
		return *a.Boolean
	case a.Type == "number" && a.Number != "":
		return a.Number
	case a.Type == "date" && a.Date != "":
		return cut(a.Date, maxValue)
	case a.Type == "choice" && a.Choice != nil && a.Choice.Label != "":
		return cut(a.Choice.Label, maxValue)
	// The Responses API can give a dropdown's choice as text.
	case a.Type == "text" && a.Field.Type == "dropdown" && a.Text != "":
		return cut(a.Text, maxValue)
	case a.Type == "choices":
		var labels []string
		for _, label := range a.labels() {
			labels = append(labels, cut(label, maxValue))
		}
		if len(labels) != 0 {
			return labels[:min(len(labels), maxAnswers)]
		}
	}
	return nil
}

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// response is one submission, as a webhook and the Responses API give it.
type response struct {
	Form      string `json:"form_id"`
	Token     string
	Submitted string `json:"submitted_at"`
	Landed    string `json:"landed_at"`
	Answers   []answer
}

type consent struct {
	Field  string `json:"f"`
	Ticked bool   `json:"t"`
	// Wording is the digest of what the person was asked: the text itself does not fit in a reference.
	Wording string `json:"h"`
}

type entry struct {
	Field string `json:"f"`
	Value any    `json:"v"`
}

// record is what is kept of a response: all of an event but the titles of the form.
type record struct {
	Form     string    `json:"f"`
	Token    string    `json:"r"`
	At       int64     `json:"a"`
	Landed   int64     `json:"s,omitempty"`
	Email    string    `json:"e"`
	First    string    `json:"n,omitempty"`
	Last     string    `json:"l,omitempty"`
	Phone    string    `json:"p,omitempty"`
	Consents []consent `json:"c,omitempty"`
	Answers  []entry   `json:"v,omitempty"`
	Omitted  bool      `json:"o,omitempty"`
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:4])
}

// only is the one question of the form that matches, by its definition or by the answers, empty when
// there is none or more than one.
func only(fields []field, answers []answer, inForm func(field) bool, answered func(answer) bool) (string, int) {
	ids := map[string]bool{}
	for _, f := range fields {
		if inForm(f) {
			ids[f.ID] = true
		}
	}
	for _, a := range answers {
		if answered != nil && answered(a) {
			ids[a.Field.ID] = true
		}
	}
	if len(ids) == 1 {
		for id := range ids {
			return id, 1
		}
	}
	return "", len(ids)
}

func ofType(kind string) (func(field) bool, func(answer) bool) {
	return func(f field) bool { return f.Type == kind }, func(a answer) bool { return a.Field.Type == kind }
}

// read takes from a response what is kept of it. A reason says why no one person can be named. The
// person is whoever the form's one email question names: with several, one may ask for someone else,
// and a hidden field can be set by anyone who has the link.
func (r response) read(fields []field) (record, string) {
	fields = flatten(fields)
	answers := map[string]answer{}
	for _, a := range r.Answers {
		answers[a.Field.ID] = a
	}
	at, err := time.Parse(time.RFC3339, r.Submitted)
	if err != nil {
		return record{}, "the response has no submission time"
	}
	inForm, answered := ofType("email")
	id, questions := only(fields, r.Answers, inForm, answered)
	if questions > 1 {
		return record{}, "the form has several email questions"
	}
	email := strings.TrimSpace(answers[id].Email)
	if id == "" || !strings.Contains(email, "@") || len(email) > maxEmail {
		return record{}, "the response has no email address"
	}
	out := record{Form: r.Form, Token: r.Token, At: at.Unix(), Email: email}
	if landed, err := time.Parse(time.RFC3339, r.Landed); err == nil {
		out.Landed = landed.Unix()
	}
	inForm, answered = ofType("phone_number")
	if id, _ := only(fields, r.Answers, inForm, answered); id != "" {
		if phone := strings.TrimSpace(answers[id].Phone); phone != "" {
			out.Phone = cut(phonenumber.Pick(phone), maxPhone)
		}
	}
	for subfield, name := range map[string]*string{"first_name": &out.First, "last_name": &out.Last} {
		if id, _ := only(fields, nil, func(f field) bool { return f.Subfield == subfield }, nil); id != "" {
			*name = cut(strings.TrimSpace(answers[id].Text), maxName)
		}
	}
	titles := map[string]field{}
	for _, f := range fields {
		titles[f.ID] = f
	}
	for _, a := range r.Answers {
		value := a.value()
		if value == nil {
			continue
		}
		if len(out.Answers) < maxAnswers {
			out.Answers = append(out.Answers, entry{Field: a.Field.ID, Value: value})
		} else {
			out.Omitted = true
		}
		ticked, label := false, ""
		switch {
		case a.Field.Type == "checkbox" && a.Type == "choices" && len(a.labels()) == 1:
			ticked, label = true, a.labels()[0]
		case a.Boolean != nil:
			ticked = *a.Boolean
		}
		if text := wording(a.Field.Type, titles[a.Field.ID].Title, label); text != "" {
			out.Consents = append(out.Consents, consent{Field: a.Field.ID, Ticked: ticked, Wording: digest(text)})
		}
	}
	return out, ""
}

// reference writes the record within the bound of a Notification reference's id. What does not fit
// is left out, a ticked consent question last of all, and no consent is made up for one left out.
func (r record) reference() (string, error) {
	for {
		data, err := json.Marshal(r)
		if err != nil {
			return "", errResponse
		}
		switch {
		case len(data) <= maxReference:
			return string(data), nil
		case slices.ContainsFunc(r.Consents, unticked):
			i := slices.IndexFunc(r.Consents, unticked)
			r.Consents = slices.Delete(slices.Clone(r.Consents), i, i+1)
		case len(r.Answers) != 0:
			r.Answers, r.Omitted = r.Answers[:len(r.Answers)-1], true
		case r.First != "" || r.Last != "" || r.Phone != "":
			r.First, r.Last, r.Phone = "", "", ""
		case len(r.Consents) != 0:
			r.Consents = r.Consents[:len(r.Consents)-1]
		default:
			return "", errResponse
		}
	}
}

func unticked(c consent) bool { return !c.Ticked }

func parseReference(id string) (record, bool) {
	var r record
	decoder := json.NewDecoder(bytes.NewReader([]byte(id)))
	decoder.UseNumber()
	ok := decoder.Decode(&r) == nil && formID.MatchString(r.Form) && responseToken.MatchString(r.Token) && r.Email != ""
	return r, ok
}

func (r record) messageID() string { return "response:" + r.Form + ":" + r.Token }

// properties are the form and its answers, each under the title of its question.
func (r record) properties(title string, fields []field) map[string]any {
	titles := map[string]string{}
	for _, f := range flatten(fields) {
		titles[f.ID] = strings.TrimSpace(f.Title)
	}
	answers := map[string]any{}
	for _, item := range r.Answers {
		name := cut(titles[item.Field], maxKey)
		if name == "" {
			continue
		}
		key := name
		for n := 2; answers[key] != nil; n++ {
			key = name + " (" + strconv.Itoa(n) + ")"
		}
		answers[key] = item.Value
	}
	properties := map[string]any{"formId": r.Form, "responseId": r.Token}
	if title != "" {
		properties["formTitle"] = title
	}
	if len(answers) != 0 {
		properties["answers"] = answers
	}
	if r.Omitted {
		properties["answersOmitted"] = true
	}
	return properties
}

func (r record) track(title string, fields []field, submission *v1.ConsentSubmission) (*v1.EventSourceResult, error) {
	properties, err := json.Marshal(r.properties(title, fields))
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: r.messageID(), OccurredAt: timestamppb.New(time.Unix(r.At, 0)), Email: r.Email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties, ConsentSubmission: submission}},
	}, nil
}

// events are the claim of who the person is and what they did.
func (r record) events(title string, fields []field, submission *v1.ConsentSubmission) ([]*v1.EventSourceResult, error) {
	traits := map[string]string{"email": r.Email}
	for name, value := range map[string]string{"firstName": r.First, "lastName": r.Last, "phone": r.Phone} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := r.track(title, fields, submission)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: r.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}
	return []*v1.EventSourceResult{identify, track}, nil
}

// submission is the person's answers to the questions of the form that take a yes or a no, as the
// form asks them. The caller has made sure that the form is the one they answered. A title or label
// other than the webhook's, as a translation would give, is left out.
func (r record) submission(form definition) *v1.ConsentSubmission {
	asked := map[string]string{}
	for _, f := range flatten(form.Fields) {
		asked[f.ID] = wording(f.Type, f.Title, f.label())
	}
	out := &v1.ConsentSubmission{FormId: r.Form, FormName: cmp.Or(strings.TrimSpace(form.Title), r.Form)}
	for _, question := range consentQuestions(form.Fields) {
		index := slices.IndexFunc(r.Consents, func(c consent) bool { return c.Field == question.GetId() })
		if index < 0 || r.Consents[index].Wording != digest(asked[question.GetId()]) {
			continue
		}
		out.Answers = append(out.Answers, &v1.ConsentAnswer{
			QuestionId: question.GetId(), Ticked: r.Consents[index].Ticked, Wording: question.GetWording(), Required: question.GetRequired(),
		})
	}
	if len(out.Answers) == 0 {
		return nil
	}
	return out
}
