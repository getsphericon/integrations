package vkads

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"golang.org/x/net/idna"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// leadsPageSize is the most VK Ads gives at once.
	leadsPageSize = 50
	timeLayout    = time.DateTime

	maxAnswers  = 50
	maxQuestion = 100
	maxValue    = 200
	maxEmail    = 254
	maxName     = 64
)

var (
	// moscow is the zone of every time VK Ads writes without one. Lead forms are younger than the last
	// change of its offset.
	moscow        = time.FixedZone("Europe/Moscow", 3*60*60)
	international = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	// national is a Russian mobile number typed with its trunk prefix, or with the country code and no
	// plus. No other country's number reads the same.
	national   = regexp.MustCompile(`^[78]9[0-9]{9}$`)
	separators = regexp.MustCompile(`[\s().-]`)
)

// text is a value VK Ads documents as a string and may write as a number.
type text string

func (t *text) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) == nil {
		// A database takes no NUL, and one lead would hold up all the others.
		*t = text(strings.TrimSpace(strings.ReplaceAll(value, "\x00", "")))
		return nil
	}
	var number json.Number
	if json.Unmarshal(data, &number) != nil {
		return errResponse
	}
	*t = text(number)
	return nil
}

type lead struct {
	ID         text
	Created    string `json:"created_at"`
	Form       text   `json:"form_id"`
	FormName   text   `json:"form_name"`
	Campaign   text   `json:"ad_plan_id"`
	Group      text   `json:"ad_group_id"`
	Banner     text   `json:"banner_id"`
	Conversion text   `json:"vk_conversion_id"`
	Contact    struct {
		FirstName text `json:"first_name"`
		Email     text
		Phone     text
		BirthDate text `json:"birth_date"`
		City      text
		Profile   text `json:"social_media_profile"`
	} `json:"contact_info"`
	Answers []struct {
		Question text                  `json:"question_text"`
		Options  []struct{ Text text } `json:"answer_options"`
		Text     text                  `json:"answer_text"`
	}
}

// position is where a read stands: the time of the last lead read, and how many leads of that very
// second were read. A lead that comes meanwhile is the newest, so it moves none of the others.
type position struct {
	From   string `json:"f,omitempty"`
	Offset int    `json:"o,omitempty"`
}

// ReadImportPage reads the leads, the oldest first.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if req.GetOauth().GetAccessToken() == "" || req.GetAccountId() != req.GetOauth().GetAccount() {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	from, err := bound(req.GetWindow().GetUpdatedFrom())
	if err != nil {
		return nil, err
	}
	until, err := bound(cmp.Or(req.GetWindow().GetUpdatedUntil(), req.GetWindow().GetOccurredBefore()))
	if err != nil {
		return nil, err
	}
	var at position
	if !from.IsZero() {
		at.From = from.In(moscow).Format(timeLayout)
	}
	if raw := req.GetCheckpoint(); len(raw) != 0 {
		if json.Unmarshal(raw, &at) != nil || at.Offset < 0 {
			return nil, errResponse
		}
		if _, err := time.ParseInLocation(timeLayout, at.From, moscow); err != nil {
			return nil, errResponse
		}
	}
	query := url.Values{"limit": {strconv.Itoa(leadsPageSize)}, "offset": {strconv.Itoa(at.Offset)}, "sorting": {"created_at,id"}}
	if at.From != "" {
		query.Set("_created_at__gte", at.From)
	}
	if !until.IsZero() {
		query.Set("_created_at__lte", until.In(moscow).Format(timeLayout))
	}
	leads, issue, err := a.leads(ctx, req.GetOauth().GetAccessToken(), query)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	reply := &v1.ReadImportPageResponse{Complete: len(leads) < leadsPageSize}
	for _, l := range leads {
		created, err := time.ParseInLocation(timeLayout, l.Created, moscow)
		// Out of order, a page would hide the leads between it and the next one.
		if err != nil || l.ID == "" || l.Created < at.From {
			return nil, errResponse
		}
		if l.Created != at.From {
			at = position{From: l.Created}
		}
		at.Offset++
		// The service's bounds are whole seconds and include the last one.
		if created.Before(from) || (!until.IsZero() && !created.Before(until)) {
			continue
		}
		operations, err := l.operations(created)
		if err != nil {
			return nil, err
		}
		reply.Operations = append(reply.Operations, operations...)
	}
	if reply.Complete {
		return reply, nil
	}
	if reply.Checkpoint, err = json.Marshal(at); err != nil {
		return nil, errResponse
	}
	return reply, nil
}

func bound(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, errResponse
	}
	return at, nil
}

// operations say who left the lead and what they answered. One with neither an email address nor a
// phone number names nobody.
func (l lead) operations(created time.Time) ([]*v1.ImportOperation, error) {
	email, phone := address(string(l.Contact.Email)), number(string(l.Contact.Phone))
	if email == "" && phone == "" {
		return []*v1.ImportOperation{{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
			ExternalId: string(l.ID), Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
		}}}}, nil
	}
	traits := map[string]any{}
	put(traits, "email", email)
	put(traits, "phone", phone)
	put(traits, "firstName", cut(string(l.Contact.FirstName), maxName))
	properties := map[string]any{"leadId": string(l.ID)}
	for name, value := range map[string]text{
		"formId": l.Form, "formName": l.FormName, "campaignId": l.Campaign, "adGroupId": l.Group, "adId": l.Banner,
		"vkConversionId": l.Conversion, "birthDate": l.Contact.BirthDate, "city": l.Contact.City, "socialProfile": l.Contact.Profile,
	} {
		put(properties, name, string(value))
	}
	if answers := l.answers(); len(answers) != 0 {
		properties["answers"] = answers
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	id, at := "lead:"+string(l.ID), timestamppb.New(created)
	return []*v1.ImportOperation{
		{Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at, Email: email, Phone: phone,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		}}},
		{Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at, Email: email, Phone: phone,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Lead Form Submitted", PropertiesJson: recorded}},
		}}},
	}, nil
}

func put(values map[string]any, name, value string) {
	if value != "" {
		values[name] = value
	}
}

// answers are the questions of the form with what the person chose and typed.
func (l lead) answers() map[string]string {
	answers := map[string]string{}
	for _, answer := range l.Answers {
		var given []string
		for _, option := range answer.Options {
			if option.Text != "" {
				given = append(given, string(option.Text))
			}
		}
		if answer.Text != "" {
			given = append(given, string(answer.Text))
		}
		if answer.Question != "" && len(given) != 0 && len(answers) < maxAnswers {
			question := cut(string(answer.Question), maxQuestion)
			for i := 2; answers[question] != ""; i++ {
				question = fmt.Sprintf("%s (%d)", cut(string(answer.Question), maxQuestion), i)
			}
			answers[question] = cut(strings.Join(given, ", "), maxValue)
		}
	}
	return answers
}

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// address is the email address of a lead, empty when it is none, so that the phone still names them.
func address(raw string) string {
	parsed, err := mail.ParseAddress(raw)
	if err != nil || parsed.Address != raw || len(raw) > maxEmail {
		return ""
	}
	if _, err := idna.Lookup.ToASCII(raw[strings.LastIndex(raw, "@")+1:]); err != nil {
		return ""
	}
	return raw
}

// number is the phone number of a lead in international format, empty when its country is not known.
func number(raw string) string {
	if picked := phonenumber.Pick(raw); international.MatchString(picked) {
		return picked
	}
	if digits := separators.ReplaceAllString(raw, ""); national.MatchString(digits) {
		return "+7" + digits[1:]
	}
	return ""
}
