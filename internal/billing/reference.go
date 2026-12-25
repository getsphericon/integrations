package billing

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Facts is what a reference keeps of its callback: what a read made later would see as it has become,
// and what the adapter reads by.
type Facts struct {
	// ID tells the occurrence from another: the delivery's and the message's id.
	ID string    `json:"e"`
	At time.Time `json:"t"`
	// The person, when the callback names them.
	Email string `json:"m,omitempty"`
	Phone string `json:"h,omitempty"`
	Name  string `json:"n,omitempty"`
	// Read holds the service's ids of what is read when the reference is resolved.
	Read       map[string]string `json:"r,omitempty"`
	Properties map[string]any    `json:"p,omitempty"`
}

// Outcome answers a callback that reports nothing.
func Outcome(outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: outcome}
}

// Verified answers a callback with the reference of its fact, named by the object it is about.
func Verified(kind, object string, facts Facts) (*v1.VerifyCallbackResponse, error) {
	var person *v1.NotificationPerson
	if facts.Email != "" || facts.Phone != "" {
		person = &v1.NotificationPerson{Email: facts.Email, Phone: facts.Phone}
	} else {
		facts.Name = ""
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		return nil, errors.New("cannot encode the facts")
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{
				Kind: kind, Id: object, DeliveryId: facts.ID, Facts: encoded, Person: person,
			}},
		}},
	}, nil
}

// Open reads a reference made by Verified. Numbers keep the digits they were written with.
func Open(reference *v1.NotificationReference) (action string, facts Facts, ok bool) {
	action, ok = Action(reference.GetKind())
	decoder := json.NewDecoder(bytes.NewReader(reference.GetFacts()))
	decoder.UseNumber()
	if !ok || decoder.Decode(&facts) != nil || facts.ID == "" {
		return "", Facts{}, false
	}
	if facts.Properties == nil {
		facts.Properties = map[string]any{}
	}
	return action, facts, true
}
