package jotform

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
	// Jotform gives its times in US Eastern time without saying so, and a minimal image has no zones.
	_ "time/tzdata"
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
)

var eastern = func() *time.Location {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return zone
}()

// question is a field of a form. Options are the choices of a question, separated by bars.
type question struct {
	Type, Text string
	Options    json.RawMessage
}

func (q question) options() []string {
	var all string
	if json.Unmarshal(q.Options, &all) != nil || all == "" {
		return nil
	}
	return strings.Split(all, "|")
}

// questions reads the fields of a form by their ids.
func (a *Adapter) questions(ctx context.Context, acc account, form string) (map[string]question, int, v1.CheckIssue, error) {
	var questions map[string]question
	status, issue, err := a.call(ctx, acc, http.MethodGet, "/form/"+form+"/questions", nil, &questions)
	return questions, status, issue, err
}

// submission is one response, as the API gives it.
type submission struct {
	ID      string
	Form    string `json:"form_id"`
	Created string `json:"created_at"`
	Status  string
	Answers answers
}

// answers are a submission's answers by the ids of their questions.
type answers map[string]struct{ Answer json.RawMessage }

// UnmarshalJSON reads no answers from an empty list, which stands for an empty object.
func (a *answers) UnmarshalJSON(data []byte) error {
	var list []json.RawMessage
	if json.Unmarshal(data, &list) == nil && len(list) == 0 {
		return nil
	}
	return json.Unmarshal(data, (*map[string]struct{ Answer json.RawMessage })(a))
}

const deleted = "DELETED"

func text(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// parts are the named parts of an answer that has several, as a name or a date.
func parts(raw json.RawMessage) map[string]string {
	var all map[string]json.RawMessage
	// An answer that is not an object has no parts.
	_ = json.Unmarshal(raw, &all)
	named := map[string]string{}
	for name, value := range all {
		named[name] = text(value)
	}
	return named
}

// chosen are the choices of an answer that are options of the question. What a person typed beside them
// is left out.
func chosen(raw json.RawMessage, options []string) []string {
	var picked []json.RawMessage
	var keyed map[string]json.RawMessage
	switch {
	case json.Unmarshal(raw, &picked) == nil:
	case json.Unmarshal(raw, &keyed) == nil:
		for _, key := range slices.Sorted(maps.Keys(keyed)) {
			if key != "other" {
				picked = append(picked, keyed[key])
			}
		}
	default:
		picked = []json.RawMessage{bytes.TrimSpace(raw)}
	}
	var named []string
	for _, value := range picked {
		if choice := text(value); choice != "" && slices.Contains(options, choice) && len(named) < maxAnswers {
			named = append(named, cut(choice, maxValue))
		}
	}
	return named
}

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// date is an answer of a date field as YYYY-MM-DD, empty when its parts are not a date.
func date(raw json.RawMessage) string {
	named := parts(raw)
	day, err := time.Parse("2006-1-2", named["year"]+"-"+named["month"]+"-"+named["day"])
	if err != nil {
		return ""
	}
	return day.Format(time.DateOnly)
}

// answer is the answer as a property, nil for free text, a file, a payment and whatever else has no
// bound of its own.
func answer(q question, raw json.RawMessage) any {
	switch q.Type {
	case "control_number", "control_spinner", "control_rating", "control_scale":
		value := cmp.Or(text(raw), string(raw))
		var number json.Number
		if json.Unmarshal([]byte(value), &number) == nil && number != "" && len(number) <= maxValue {
			return number
		}
	case "control_datetime":
		if day := date(raw); day != "" {
			return day
		}
	case "control_dropdown", "control_radio", "control_checkbox":
		switch picked := chosen(raw, q.options()); {
		case len(picked) == 0:
		case q.Type == "control_checkbox" || len(picked) > 1:
			return picked
		default:
			return picked[0]
		}
	}
	return nil
}

// reported are the questions whose answers become properties. From a HIPAA account none do: even a
// choice can tell of a person's health.
func (acc account) reported(questions map[string]question) map[string]question {
	if acc.region == "hipaa" {
		return nil
	}
	return questions
}

// record is what an event is made of.
type record struct {
	at                        time.Time
	email, first, last, phone string
}

// ordered are the ids of the questions in the order of their numbers.
func ordered(questions map[string]question) []string {
	return slices.SortedFunc(maps.Keys(questions), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	})
}

// only is the answer of the one question of the type, nil when the form has none or several.
func (s submission) only(questions map[string]question, kind string) json.RawMessage {
	var found []json.RawMessage
	for id, q := range questions {
		if q.Type == kind {
			found = append(found, s.Answers[id].Answer)
		}
	}
	if len(found) != 1 {
		return nil
	}
	return found[0]
}

// read says whom a submission is about and when it was made. A reason says why no event can be made of
// it, and skipped is that reason as an import reports it. The person is the one address the form's
// email fields hold: with several, one may be someone else's, and any other field can ask for that.
func (s submission) read(questions map[string]question) (kept record, reason string, skipped v1.SkippedRecordReason) {
	at, err := time.ParseInLocation(time.DateTime, s.Created, eastern)
	if err != nil {
		return record{}, "the submission has no time", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	kept = record{at: at}
	for id, q := range questions {
		if q.Type != "control_email" {
			continue
		}
		value := text(s.Answers[id].Answer)
		address, err := mail.ParseAddress(value)
		if err != nil || address.Address != value || len(value) > maxEmail {
			continue
		}
		if kept.email != "" && !strings.EqualFold(kept.email, value) {
			return record{at: at}, "the submission has several email addresses", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
		}
		// Of two spellings the lower one is taken, whichever field is read first.
		if kept.email == "" || value > kept.email {
			kept.email = value
		}
	}
	if kept.email == "" {
		return record{at: at}, "the submission has no email address", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	name := parts(s.only(questions, "control_fullname"))
	kept.first, kept.last = cut(name["first"], maxName), cut(name["last"], maxName)
	number := parts(s.only(questions, "control_phone"))
	if phone := cmp.Or(number["full"], strings.TrimSpace(number["area"]+" "+number["phone"])); phone != "" {
		kept.phone = cut(phonenumber.Pick(phone), maxPhone)
	}
	return kept, "", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
}

func (s submission) messageID() string { return "submission:" + s.ID }

// properties are the form and its answers, each under the title of its question.
func (s submission) properties(title string, questions map[string]question) map[string]any {
	answers := map[string]any{}
	omitted := false
	for _, id := range ordered(questions) {
		q := questions[id]
		value, name := answer(q, s.Answers[id].Answer), cut(strings.TrimSpace(q.Text), maxKey)
		if value == nil || name == "" {
			continue
		}
		if len(answers) == maxAnswers {
			omitted = true
			break
		}
		key := name
		for n := 2; answers[key] != nil; n++ {
			key = name + " (" + strconv.Itoa(n) + ")"
		}
		answers[key] = value
	}
	properties := map[string]any{"formId": s.Form, "responseId": s.ID}
	if title = strings.TrimSpace(title); title != "" {
		properties["formTitle"] = title
	}
	if len(answers) != 0 {
		properties["answers"] = answers
	}
	if omitted {
		properties["answersOmitted"] = true
	}
	return properties
}

// track carries no consent: Jotform gives neither what the person was shown nor when they were shown
// it, so what the form asks now is no evidence of what they agreed to.
func (s submission) track(kept record, title string, questions map[string]question) (*v1.EventSourceResult, error) {
	properties, err := json.Marshal(s.properties(title, questions))
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: s.messageID(), OccurredAt: timestamppb.New(kept.at), Email: kept.email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
	}, nil
}

// events are the claim of who the person is and what they did.
func (s submission) events(kept record, title string, questions map[string]question) ([]*v1.EventSourceResult, error) {
	traits := map[string]string{"email": kept.email}
	for name, value := range map[string]string{"firstName": kept.first, "lastName": kept.last, "phone": kept.phone} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := s.track(kept, title, questions)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: kept.email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}
	return []*v1.EventSourceResult{identify, track}, nil
}
