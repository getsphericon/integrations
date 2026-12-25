package smtp

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Mailjet's "sent" is the receiving server accepting a message, and it reports no delay
// (https://dev.mailjet.com/docs/email-api/webhooks/event-types).
var mailjetStatuses = map[string]v1.DeliveryStatus{
	"sent":    v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	"bounce":  v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
	"blocked": v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	"spam":    v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT,
}

// mailjetDead are the errors that say the address or its domain does not exist. Mailjet also calls a
// refusal for the sender's reputation, the content or a full mailbox a bounce, and a permanent one of
// those says nothing against the address.
// https://dev.mailjet.com/docs/email-api/webhooks/values-for-errors
var mailjetDead = map[string]bool{
	"": true, "user unknown": true, "mailbox inactive": true, "invalid domain": true, "no mail host": true, "typofix": true,
}

type mailjetEvent struct {
	Event string      `json:"event"`
	Email string      `json:"email"`
	Time  json.Number `json:"time"`
	// Mailjet's own number for the message.
	MessageID  json.Number `json:"MessageID"`
	CustomID   string      `json:"CustomID"`
	Payload    string      `json:"Payload"`
	HardBounce bool        `json:"hard_bounce"`
	Error      string      `json:"error"`
	Comment    string      `json:"comment"`
}

// Mailjet signs nothing, so a callback is held to the username and password written into its URL. A
// webhook that groups events posts an array of the events it otherwise posts one by one
// (https://dev.mailjet.com/docs/email-api/webhooks/best-practices).
func verifyMailjet(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifyBasicAuth(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	events, err := oneOrMany(req.GetBody())
	if err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return batchFeedback(events, readMailjetEvent)
}

// readMailjetEvent answers with no notice for an event there is nothing to report about, and false
// for one that cannot be read.
func readMailjetEvent(raw json.RawMessage) (*v1.DeliveryNotice, bool) {
	name, ok := eventName(raw)
	status, reported := mailjetStatuses[name]
	if !ok || !reported {
		return nil, ok
	}
	var event mailjetEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, false
	}
	notice := event.notice(status)
	return notice, addressed(notice)
}

// eventID names an event by what a retry repeats, as Mailjet gives an event no id.
func (e *mailjetEvent) eventID() string {
	if e.Time == "" || e.MessageID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{e.Event, e.Time.String(), e.MessageID.String(), e.Email}, "\n")))
	return hex.EncodeToString(sum[:])
}

func (e *mailjetEvent) notice(status v1.DeliveryStatus) *v1.DeliveryNotice {
	return &v1.DeliveryNotice{
		EventId: e.eventID(), Destination: e.Email, Status: status, MessageId: bracketedID(e.Payload),
		Email: &v1.EmailDeliveryDetails{
			Reason:     cmp.Or(e.Comment, e.Error),
			HardBounce: status == v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED && e.HardBounce && mailjetDead[e.Error],
			TestSend:   e.CustomID == originTag+"test",
		},
	}
}
