package smtp

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The signature covers a callback's timestamp and token, not its age, so verification bounds it.
// Mailgun retries a callback it could not deliver for 8 hours
// (https://documentation.mailgun.com/docs/mailgun/user-manual/webhooks/webhook-retries) and does not
// say whether a retry is signed anew, so the first attempt's timestamp must stay valid that long.
// The rest of mailgunMaxAge is room for late processing, which Mailgun warns about, and
// mailgunMaxAhead for a caller's clock that runs behind.
const (
	mailgunMaxAge   = 24 * time.Hour
	mailgunMaxAhead = 5 * time.Minute
)

type mailgunEnvelope struct {
	Signature struct {
		Timestamp json.Number `json:"timestamp"`
		Token     string      `json:"token"`
		Signature string      `json:"signature"`
	} `json:"signature"`
	EventData json.RawMessage `json:"event-data"`
}

type mailgunEvent struct {
	Event         string         `json:"event"`
	ID            string         `json:"id"`
	Recipient     string         `json:"recipient"`
	Severity      string         `json:"severity"`
	Reason        string         `json:"reason"`
	UserVariables map[string]any `json:"user-variables"`
	Domain        struct {
		Name string `json:"name"`
	} `json:"domain"`
	Reject struct {
		Reason string `json:"reason"`
	} `json:"reject"`
	DeliveryStatus struct {
		Description string `json:"description"`
		Message     string `json:"message"`
	} `json:"delivery-status"`
	Message struct {
		Headers map[string]string `json:"headers"`
	} `json:"message"`
}

func verifyMailgun(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	var env mailgunEnvelope
	if err := json.Unmarshal(req.GetBody(), &env); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	sig := env.Signature
	signature, err := hex.DecodeString(sig.Signature)
	if sig.Timestamp == "" || sig.Token == "" || err != nil || len(signature) != sha256.Size {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	matched := false
	for _, key := range []string{req.GetCredentials()["signingKey"], req.GetCredentials()["previousSigningKey"]} {
		if key != "" {
			mac := hmac.New(sha256.New, []byte(key))
			_, _ = mac.Write([]byte(sig.Timestamp.String() + sig.Token))
			matched = hmac.Equal(mac.Sum(nil), signature) || matched
		}
	}
	// The signature leaves the body out, so the caller holds the token to one body (signed_nonce).
	if !matched || !mailgunFresh(sig.Timestamp) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var event mailgunEvent
	if err := json.Unmarshal(env.EventData, &event); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	out := verifiedFeedback(event.notice())
	if out.GetOutcome() == v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED {
		out.SignedNonce = sig.Token
	}
	return out
}

// mailgunFresh reports whether a signed Unix time in seconds is within the bounds around now.
func mailgunFresh(timestamp json.Number) bool {
	seconds, err := timestamp.Int64()
	if err != nil {
		return false
	}
	age := time.Since(time.Unix(seconds, 0))
	return age <= mailgunMaxAge && age >= -mailgunMaxAhead
}

func (e *mailgunEvent) notice() *v1.DeliveryNotice {
	if !strings.Contains(e.Recipient, "@") {
		return nil // Redacted recipients are not actionable.
	}
	details := &v1.EmailDeliveryDetails{
		SendingDomain: cmp.Or(senderDomain(e.Message.Headers["from"]), e.Domain.Name),
		TestSend:      e.UserVariables["sphericon-origin"] == "test",
	}
	n := &v1.DeliveryNotice{EventId: e.ID, Destination: e.Recipient, Email: details}
	if id := strings.Trim(e.Message.Headers["message-id"], "<>"); id != "" {
		n.MessageId = "<" + id + ">"
	}
	why := cmp.Or(e.DeliveryStatus.Description, e.DeliveryStatus.Message, e.Reason)
	switch e.Event {
	case "complained":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	case "delivered":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "rejected":
		n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, e.Reject.Reason
	case "failed":
		switch {
		case e.Severity == "permanent" && strings.HasPrefix(e.Reason, "suppress"):
			n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, e.Reason
		case e.Severity == "permanent":
			n.Status, details.HardBounce, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, true, why
		case e.Severity == "temporary":
			n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED, why
		default:
			return nil
		}
	default:
		return nil
	}
	return n
}
