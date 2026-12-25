package tally

import (
	"cmp"
	"encoding/json"
	"regexp"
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
	maxPhone   = 32
)

var submissionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// field is one question of a response with the answer given to it, if any.
type field struct {
	id, title, kind string
	value           json.RawMessage
	// options are the texts of the choices, by what an answer may name them with.
	options map[string]string
}

// chosen are the texts of the choices an answer names. A value that names none, as one typed in
// by the person, is left out.
func (f field) chosen() []string {
	var named []string
	if json.Unmarshal(f.value, &named) != nil {
		var one string
		if json.Unmarshal(f.value, &one) != nil {
			return nil
		}
		named = []string{one}
	}
	var texts []string
	for _, name := range named {
		if text := f.options[name]; text != "" && len(texts) < maxAnswers {
			texts = append(texts, cut(text, maxValue))
		}
	}
	return texts
}

func (f field) text() string {
	var text string
	if json.Unmarshal(f.value, &text) != nil {
		return ""
	}
	return strings.TrimSpace(text)
}

// answer is the answer as a property, nil for free text, a file, a payment and whatever else has no
// bound of its own.
func (f field) answer() any {
	switch f.kind {
	case "INPUT_NUMBER", "RATING", "LINEAR_SCALE":
		var number json.Number
		if json.Unmarshal(f.value, &number) == nil && number != "" {
			return number
		}
	case "INPUT_DATE", "INPUT_TIME":
		if text := f.text(); text != "" {
			return cut(text, maxValue)
		}
	case "MULTIPLE_CHOICE", "DROPDOWN":
		switch texts := f.chosen(); len(texts) {
		case 0:
		case 1:
			return texts[0]
		default:
			return texts
		}
	case "CHECKBOXES", "MULTI_SELECT", "RANKING":
		if texts := f.chosen(); len(texts) != 0 {
			return texts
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

// response is one submission, as a webhook and the Submissions API give it.
type response struct {
	form, title, id, submitted string
	fields                     []field
}

func (r response) messageID() string { return "response:" + r.form + ":" + r.id }

// only is the one question of the given type, and how many there are.
func (r response) only(kind string) (field, int) {
	var found field
	seen := map[string]bool{}
	for _, f := range r.fields {
		if f.kind == kind && !seen[f.id] {
			seen[f.id], found = true, f
		}
	}
	if len(seen) != 1 {
		return field{}, len(seen)
	}
	return found, 1
}

// record is what an event is made of.
type record struct {
	at           time.Time
	email, phone string
}

// read says whom a response is about and when it was given. A reason says why no event can be made of
// it, and skipped is that reason as an import reports it. The person is whoever the form's one email
// question names: with several, one may ask for someone else, and a hidden field can be set by anyone
// who has the link.
func (r response) read() (kept record, reason string, skipped v1.SkippedRecordReason) {
	at, err := time.Parse(time.RFC3339, r.submitted)
	if err != nil {
		return record{}, "the response has no submission time", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	question, questions := r.only("INPUT_EMAIL")
	if questions > 1 {
		return record{}, "the form has several email questions", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
	}
	email := question.text()
	if !strings.Contains(email, "@") || len(email) > maxEmail {
		return record{}, "the response has no email address", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	kept = record{at: at, email: email}
	if question, questions := r.only("INPUT_PHONE_NUMBER"); questions == 1 {
		if phone := question.text(); phone != "" {
			kept.phone = cut(phonenumber.Pick(phone), maxPhone)
		}
	}
	return kept, "", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
}

// properties are the form and its answers, each under the title of its question.
func (r response) properties() map[string]any {
	answers := map[string]any{}
	omitted := false
	for _, f := range r.fields {
		value, name := f.answer(), cut(strings.TrimSpace(f.title), maxKey)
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
	properties := map[string]any{"formId": r.form, "responseId": r.id}
	if title := strings.TrimSpace(r.title); title != "" {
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

// track carries no consent: Tally gives neither what the person was shown nor when they were shown
// it, so what the form asks now is no evidence of what they agreed to.
func (r response) track(kept record) (*v1.EventSourceResult, error) {
	properties, err := json.Marshal(r.properties())
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: r.messageID(), OccurredAt: timestamppb.New(kept.at), Email: kept.email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
	}, nil
}

// events are the claim of who the person is and what they did.
func (r response) events(kept record) ([]*v1.EventSourceResult, error) {
	traits := map[string]string{"email": kept.email}
	if kept.phone != "" {
		traits["phone"] = kept.phone
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := r.track(kept)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: kept.email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}
	return []*v1.EventSourceResult{identify, track}, nil
}
