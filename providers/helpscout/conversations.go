package helpscout

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	eventHeader  = "X-HelpScout-Event"
	createdEvent = "convo.created"
	statusEvent  = "convo.status"
)

// Help Scout signs the body alone and sends no time or delivery id, so a repeated delivery is told by
// ids made of what it says.
var signature = webhookhmac.Scheme{SignatureHeader: "X-HelpScout-Signature", Encoding: webhookhmac.Base64, Hash: webhookhmac.SHA1}

// conversation is the part of a webhook's conversation the adapter reads. No subject, preview or
// thread is read.
type conversation struct {
	ID     int64
	Status string
	State  string
	// IsDraft stands in the webhook's description, which has no State and spells it as a string.
	IsDraft   any       `json:"isDraft"`
	CreatedAt time.Time `json:"createdAt"`
	ClosedAt  time.Time `json:"closedAt"`
	Source    struct {
		Type string
		Via  string
	}
	PrimaryCustomer person `json:"primaryCustomer"`
	// Customer is what Help Scout's description of the webhook calls the same person.
	Customer person
}

// person is spelled with first and last in the conversation of the API, and with firstName, lastName
// and a phone in Help Scout's description of the webhook.
type person struct {
	Email     string
	Phone     string
	First     string
	Last      string
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[signingSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event string
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), eventHeader) && len(header.GetValues()) == 1 {
			event = string(header.GetValues()[0])
		}
	}
	if req.GetMethod() != http.MethodPost || event == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if event != createdEvent && event != statusEvent {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	var said conversation
	if json.Unmarshal(req.GetBody(), &said) != nil || said.ID <= 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	customer := cmp.Or(said.PrimaryCustomer, said.Customer)
	// The person is named by email, and by phone only without one.
	var phone string
	if customer.Email == "" {
		phone = phonenumber.Pick(customer.Phone)
	}
	id := strconv.FormatInt(said.ID, 10)
	action, at, messageID := "Conversation Opened", said.CreatedAt, ID+":"+id+":opened"
	if event == statusEvent {
		action, at = "Conversation Closed", said.ClosedAt
		// A conversation reopened and closed again is closed at another time.
		messageID = ID + ":" + id + ":closed:" + strconv.FormatInt(at.Unix(), 10)
	}
	var reason string
	switch {
	case said.State == "deleted" || said.State == "draft" || said.IsDraft == true || said.IsDraft == "true":
		reason = "the conversation is deleted or a draft"
	case said.Status == "spam":
		reason = "the conversation is spam"
	case event == statusEvent && said.Status != "closed":
		reason = "the conversation is not closed"
	case said.Source.Via != "customer":
		reason = "the conversation was not started by a customer"
	case customer.Email == "" && phone == "":
		reason = "the conversation's customer has no email address or phone number"
	case at.IsZero():
		reason = "the conversation says no time of it"
	}
	if reason != "" {
		// A reopening may still say when the conversation was closed, and must not pass for that closing.
		return verified(&v1.BusinessEvents{DeliveryId: messageID + ":ignored", Operations: []*v1.EventSourceResult{
			{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
		}}), nil
	}
	traits := map[string]string{}
	for name, value := range map[string]string{
		"email": customer.Email, "phone": phone,
		"firstName": cmp.Or(customer.FirstName, customer.First), "lastName": cmp.Or(customer.LastName, customer.Last),
	} {
		if value != "" {
			traits[name] = value
		}
	}
	properties := map[string]string{"conversationId": id}
	if said.Source.Type != "" {
		properties["channel"] = said.Source.Type
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	occurred := timestamppb.New(at)
	return verified(&v1.BusinessEvents{DeliveryId: messageID, Operations: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: messageID, OccurredAt: occurred, Phone: phone,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: messageID, OccurredAt: occurred, Phone: phone,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	}}), nil
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
	}
}
