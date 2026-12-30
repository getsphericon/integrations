package onesignal

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const authorizationHeader = "Authorization"

// eventTemplate is the body the customer pastes into the event stream. OneSignal sends whatever the
// stream's author writes, so VerifyCallback reads exactly these fields.
// https://documentation.onesignal.com/docs/en/event-streams-data
const eventTemplate = `{"kind": "{{ event.kind }}", "id": "{{ event.id }}", "message_id": "{{ message.id }}", "external_id": "{{ event.external_id }}"}`

type event struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	MessageID  string `json:"message_id"`
	ExternalID string `json:"external_id"`
}

func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	if !authorized(req) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var received event
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &received) != nil || received.Kind == "" {
		return malformed, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	notice := &v1.DeliveryNotice{EventId: received.ID, MessageId: received.MessageID, Destination: received.ExternalID}
	switch received.Kind {
	case "message.push.received":
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "message.push.clicked":
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_CLICKED
	case "message.push.failed":
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	case "message.push.unsubscribed":
		// The push service found the device's token dead when this message was sent. It is not an
		// opt-out. https://documentation.onesignal.com/docs/en/event-streams-data#event-kind-reference
		notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
		notice.FailureKind = v1.FailureKind_FAILURE_KIND_DESTINATION
	default:
		return response, nil
	}
	if received.ID == "" {
		return malformed, nil
	}
	// OneSignal keeps a message for 30 days and may leave it out of a later event. Refusing such an
	// event would, repeated, make OneSignal disable the stream.
	if received.MessageID == "" {
		return response, nil
	}
	response.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{notice}}}
	return response, nil
}

// authorized compares the header that the customer added to the event stream: Event Streams are not
// signed. https://documentation.onesignal.com/docs/en/event-streams#authentication-headers
func authorized(req *v1.VerifyCallbackRequest) bool {
	var values [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), authorizationHeader) {
			values = append(values, header.GetValues()...)
		}
	}
	token := req.GetAccount().GetCredentials().GetValues()["webhookToken"]
	return token != "" && len(values) == 1 && subtle.ConstantTimeCompare(values[0], []byte("Bearer "+token)) == 1
}
