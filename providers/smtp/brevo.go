package smtp

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var brevoStatuses = map[string]v1.DeliveryStatus{
	"delivered":   v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	"deferred":    v1.DeliveryStatus_DELIVERY_STATUS_DELAYED,
	"hard_bounce": v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
	"soft_bounce": v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
	"blocked":     v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	// An address Brevo will not send to; not reported as a hard bounce on its word alone.
	"invalid_email": v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	"error":         v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	// Brevo posts a spam report under either name.
	"spam":      v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT,
	"complaint": v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT,
}

type brevoEvent struct {
	Event     string      `json:"event"`
	Email     string      `json:"email"`
	MessageID string      `json:"message-id"`
	Custom    string      `json:"X-Mailin-custom"`
	Reason    string      `json:"reason"`
	Time      json.Number `json:"ts_event"`
	SentTime  json.Number `json:"ts"`
	// Brevo names the tag of X-Mailin-Tag in "tag", see hasTag, and in "tags".
	Tag  json.RawMessage `json:"tag"`
	Tags []string        `json:"tags"`
}

// Brevo signs nothing, so a callback is held to the username and password of its webhook. A webhook
// that sends in batches posts an array of the events it otherwise posts one by one
// (https://developers.brevo.com/docs/batch-webhooks).
func verifyBrevo(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifyBasicAuth(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	events, err := oneOrMany(req.GetBody())
	if err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return batchFeedback(events, readBrevoEvent)
}

// readBrevoEvent answers with no notice for an event there is nothing to report about, and false
// for one that cannot be read.
func readBrevoEvent(raw json.RawMessage) (*v1.DeliveryNotice, bool) {
	name, ok := eventName(raw)
	status, reported := brevoStatuses[name]
	if !ok || !reported {
		return nil, ok
	}
	var event brevoEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, false
	}
	notice := event.notice(status)
	return notice, addressed(notice)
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

// hasTag reads a "tag", which is a tag, a list of them, or a string with the JSON of such a list
// (https://developers.brevo.com/docs/transactional-webhooks).
func hasTag(raw json.RawMessage, tag string) bool {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == tag {
			return true
		}
		raw = json.RawMessage(text)
	}
	var list []string
	return json.Unmarshal(raw, &list) == nil && slices.Contains(list, tag)
}

func (e *brevoEvent) notice(status v1.DeliveryStatus) *v1.DeliveryNotice {
	test := originTag + "test"
	details := &v1.EmailDeliveryDetails{
		Reason:     e.Reason,
		HardBounce: e.Event == "hard_bounce",
		TestSend:   slices.Contains(e.Tags, test) || hasTag(e.Tag, test),
	}
	return &v1.DeliveryNotice{
		EventId: e.eventID(), Destination: e.Email, Status: status, Email: details,
		MessageId: bracketedID(cmp.Or(e.Custom, e.MessageID)),
	}
}
