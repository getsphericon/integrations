package webflow

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	action = "Form Submitted"

	maxAnswers = 50
	maxName    = 200
	maxKey     = 100
	maxEmail   = 254
)

var (
	// number takes no more than six digits before the point: a longer one can be a phone, card or
	// identity number.
	number = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,5})(\.[0-9]{1,10})?$`)
	// secretName is a field name that speaks of a password, a PIN or a code.
	secretName = regexp.MustCompile(`(?i)passw|passc|code|(^|[^a-z])pin([^a-z]|$)`)
)

// record is what is kept of a submission until its form says what each field is. It is the facts of a
// Notification reference, whose id is the submission's.
type record struct {
	Site    string `json:"s,omitempty"`
	Form    string `json:"f"`
	Element string `json:"l,omitempty"`
	ID      string `json:"-"`
	At      int64  `json:"a"`
	Email   string `json:"e"`
	// EmailFields are the names of the fields that hold the address.
	EmailFields []string `json:"n"`
	// Values are the answers that are a yes, a no or a short number, by field name. No other answer is
	// kept: it may hold free text, a secret or what names the person.
	Values  map[string]string `json:"v,omitempty"`
	Omitted bool              `json:"o,omitempty"`
}

// scalar is a value of a submission as text.
func scalar(raw json.RawMessage) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return ""
	}
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case json.Number:
		return value.String()
	case bool:
		return strconv.FormatBool(value)
	}
	return ""
}

func isEmail(value string) bool {
	if len(value) > maxEmail {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value
}

// read takes from a submission what is kept of it. A reason says why no event can be made of it, and
// skipped is that reason as an import reports it. The person is the one address the submission holds:
// with several, one may be someone else's.
func read(id, form, element, submitted string, data map[string]json.RawMessage) (kept record, reason string, skipped v1.SkippedRecordReason) {
	at, err := time.Parse(time.RFC3339, submitted)
	if err != nil {
		return record{}, "the submission has no time", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	kept = record{Form: form, Element: element, ID: id, At: at.Unix(), Values: map[string]string{}}
	for _, name := range slices.Sorted(maps.Keys(data)) {
		value := scalar(data[name])
		switch {
		case len(name) > maxName:
		case isEmail(value):
			if kept.Email != "" && !strings.EqualFold(kept.Email, value) {
				return record{}, "the submission has several email addresses", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
			}
			kept.Email, kept.EmailFields = cmp.Or(kept.Email, value), append(kept.EmailFields, name)
		case !secretName.MatchString(name) && (value == "true" || value == "false" || number.MatchString(value)):
			if len(kept.Values) == maxAnswers {
				kept.Omitted = true
				continue
			}
			kept.Values[name] = value
		}
	}
	if kept.Email == "" {
		return record{}, "the submission has no email address", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	}
	return kept, "", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED
}

func (r record) messageID() string { return "submission:" + r.ID }

// reference keeps the record until the form is read. Answers that do not fit in the facts are left out.
func (r record) reference() (*v1.NotificationReference, error) {
	for {
		facts, err := json.Marshal(r)
		if err != nil {
			return nil, errResponse
		}
		switch {
		case len(facts) <= integrations.MaxNotificationFactsBytes:
			return &v1.NotificationReference{
				Kind: submissionKind, Id: r.ID, DeliveryId: r.messageID(), Facts: facts,
				Person: &v1.NotificationPerson{Email: r.Email},
			}, nil
		case len(r.Values) != 0:
			delete(r.Values, slices.Max(slices.Collect(maps.Keys(r.Values))))
			r.Omitted = true
		default:
			return nil, errResponse
		}
	}
}

// emailField reports whether the form has the address in an Email field: a text field can ask for
// someone else's.
func (r record) emailField(f form) bool {
	return slices.ContainsFunc(r.EmailFields, func(name string) bool { return f.Fields[name] == "Email" })
}

const noEmailField = "the form has no email field that holds the address"

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// properties are the form and the answers that are a number, a yes or a no, under the names of their
// fields.
func (r record) properties(f form) map[string]any {
	answers := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(r.Values)) {
		kind, known := f.Fields[name]
		value, key := r.Values[name], cut(strings.TrimSpace(name), maxKey)
		switch {
		// A name the form does not have is what someone posted, and may be anything.
		case !known || key == "" || kind == "Phone" || kind == "Password":
		case value == "true" || value == "false":
			answers[key] = value == "true"
		case kind == "Number" && number.MatchString(value):
			answers[key] = json.Number(value)
		}
	}
	// The element keeps its id when the site is published again.
	properties := map[string]any{"formId": cmp.Or(r.Element, r.Form), "responseId": r.ID}
	if title := strings.TrimSpace(f.DisplayName); title != "" {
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

// track carries no consent: Webflow keeps neither what the person was shown nor whether a box had to
// be ticked.
func (r record) track(f form) (*v1.EventSourceResult, error) {
	properties, err := json.Marshal(r.properties(f))
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: r.messageID(), OccurredAt: timestamppb.New(time.Unix(r.At, 0)), Email: r.Email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
	}, nil
}

// events are the claim of who the person is and what they did.
func (r record) events(f form) ([]*v1.EventSourceResult, error) {
	traits := map[string]string{"email": r.Email}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := r.track(f)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: r.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}
	return []*v1.EventSourceResult{identify, track}, nil
}
