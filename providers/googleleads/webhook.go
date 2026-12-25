package googleleads

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	action   = "Lead Form Submitted"
	maxID    = 512
	maxEmail = 254
)

// lead is what is read of the webhook's payload.
type lead struct {
	ID      string `json:"lead_id"`
	Key     string `json:"google_key"`
	Test    bool   `json:"is_test"`
	Columns []struct {
		ID    string `json:"column_id"`
		Value string `json:"string_value"`
	} `json:"user_column_data"`
	Form       json.Number `json:"form_id"`
	Campaign   json.Number `json:"campaign_id"`
	AdGroup    json.Number `json:"adgroup_id"`
	Creative   json.Number `json:"creative_id"`
	AssetGroup json.Number `json:"asset_group_id"`
	Source     string      `json:"lead_source"`
	Submitted  string      `json:"lead_submit_time"`
}

// columns are the values by column. Google does not say whether a question takes a choice or free
// text, so no answer to a question is kept: only who the person is and whether their phone number
// was verified.
func (l lead) columns() map[string]string {
	values := map[string]string{}
	for _, column := range l.Columns {
		values[column.ID] = strings.TrimSpace(column.Value)
	}
	return values
}

func traits(values map[string]string) map[string]string {
	first, last := values["FIRST_NAME"], values["LAST_NAME"]
	if first == "" && last == "" {
		first, last, _ = strings.Cut(values["FULL_NAME"], " ")
		last = strings.TrimSpace(last)
	}
	phone := cmp.Or(values["PHONE_NUMBER"], values["WORK_PHONE"])
	if phone != "" {
		phone = phonenumber.Pick(phone)
	}
	out := map[string]string{}
	for name, value := range map[string]string{
		"email": cmp.Or(values["EMAIL"], values["WORK_EMAIL"]), "firstName": first, "lastName": last, "phone": phone,
	} {
		if value != "" {
			out[name] = value
		}
	}
	return out
}

func (l lead) properties(values map[string]string) map[string]any {
	properties := map[string]any{"leadId": l.ID}
	// Google writes zero where a lead has no such thing.
	for name, id := range map[string]json.Number{
		"formId": l.Form, "campaignId": l.Campaign, "adGroupId": l.AdGroup, "adId": l.Creative, "assetGroupId": l.AssetGroup,
	} {
		if id != "" && id != "0" {
			properties[name] = id.String()
		}
	}
	if l.Source == "LEAD_FORM" || l.Source == "CONVERSATIONAL_AGENT" {
		properties["leadSource"] = l.Source
	}
	if verified, err := strconv.ParseBool(values["PHONE_NUMBER_VERIFIED"]); err == nil {
		properties["phoneVerified"] = verified
	}
	return properties
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// verified answers as Google asks a lead to be accepted.
func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("{}"), ContentType: "application/json"}
	return reply
}

func ignored(delivery, reason string) *v1.VerifyCallbackResponse {
	return verified(&v1.BusinessEvents{DeliveryId: delivery, Operations: []*v1.EventSourceResult{
		{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
	}})
}

// VerifyCallback reads one lead that carries the Member's key. The person is named by email alone:
// an id of Google's is of the lead, not of the person.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var sent lead
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &sent) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	key := req.GetSettings()[keySetting]
	if key == "" || subtle.ConstantTimeCompare([]byte(sent.Key), []byte(key)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	if sent.ID == "" || len(sent.ID) > maxID {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	id := "lead:" + sent.ID
	// A test must not take the delivery of a lead, whatever id Google gives it.
	if sent.Test {
		return ignored("test:"+sent.ID, "a test lead"), nil
	}
	values := sent.columns()
	person := traits(values)
	email := person["email"]
	if !strings.Contains(email, "@") || len(email) > maxEmail {
		return ignored(id, "the lead has no email address"), nil
	}
	claim, claimErr := json.Marshal(person)
	properties, propertiesErr := json.Marshal(sent.properties(values))
	if cmp.Or(claimErr, propertiesErr) != nil {
		return nil, errResponse
	}
	// A lead that does not say when it was submitted has no time of its own.
	var at *timestamppb.Timestamp
	if submitted, err := time.Parse(time.RFC3339, sent.Submitted); err == nil {
		at = timestamppb.New(submitted)
	}
	return verified(&v1.BusinessEvents{DeliveryId: id, Operations: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
		},
	}}), nil
}
