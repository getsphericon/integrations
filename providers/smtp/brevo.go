package smtp

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// brevoOriginTag starts the tag that names the origin of a message.
const brevoOriginTag = "sphericon-origin-"

type brevoEvent struct {
	Event     string      `json:"event"`
	Email     string      `json:"email"`
	MessageID string      `json:"message-id"`
	Custom    string      `json:"X-Mailin-custom"`
	Reason    string      `json:"reason"`
	Time      json.Number `json:"ts_event"`
	SentTime  json.Number `json:"ts"`
	// Brevo names the tag of X-Mailin-Tag in "tag", as a string, and in "tags".
	Tag  string   `json:"tag"`
	Tags []string `json:"tags"`
}

// Brevo signs nothing, so a callback is held to the username and password of its webhook. A webhook
// that sends in batches posts an array of the events it otherwise posts one by one
// (https://developers.brevo.com/docs/batch-webhooks).
func verifyBrevo(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifyBasicAuth(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	body := bytes.TrimSpace(req.GetBody())
	if !bytes.HasPrefix(body, []byte("[")) {
		body = slices.Concat([]byte("["), body, []byte("]"))
	}
	var events []brevoEvent
	if err := json.Unmarshal(body, &events); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	notices := make([]*v1.DeliveryNotice, len(events))
	for i := range events {
		notices[i] = events[i].notice()
	}
	return verifiedFeedback(notices...)
}

// eventID names an event by what a retry repeats. Brevo's "id" is the webhook's, the same for every
// event it posts.
func (e *brevoEvent) eventID() string {
	at := cmp.Or(e.Time.String(), e.SentTime.String())
	if at == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{e.Event, at, e.MessageID, e.Email}, "\n")))
	return hex.EncodeToString(sum[:])
}

func (e *brevoEvent) notice() *v1.DeliveryNotice {
	test := brevoOriginTag + "test"
	details := &v1.EmailDeliveryDetails{
		Reason:   e.Reason,
		TestSend: slices.Contains(e.Tags, test) || strings.Contains(e.Tag, test),
	}
	n := &v1.DeliveryNotice{
		EventId: e.eventID(), Destination: e.Email, Email: details,
		MessageId: bracketedID(cmp.Or(e.Custom, e.MessageID)),
	}
	switch e.Event {
	case "delivered":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "deferred":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
	case "hard_bounce":
		n.Status, details.HardBounce = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, true
	case "soft_bounce":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED
	case "blocked", "invalid_email", "error":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
	case "spam":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	default:
		return nil
	}
	return n
}
