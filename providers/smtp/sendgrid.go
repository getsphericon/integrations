package smtp

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// SendGrid retries a callback for up to 24 hours
// (https://www.twilio.com/docs/sendgrid/for-developers/tracking-events/getting-started-event-webhook)
// and does not say whether a retry is signed anew, so a first attempt's timestamp stays valid for
// that long and an hour of late processing.
const (
	sendgridMaxAge   = 25 * time.Hour
	sendgridMaxAhead = 5 * time.Minute
)

type sendgridEvent struct {
	Event    string `json:"event"`
	ID       string `json:"sg_event_id"`
	Email    string `json:"email"`
	SMTPID   string `json:"smtp-id"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Response string `json:"response"`
	// Unique arguments come back as fields of the event.
	Origin string `json:"sphericon-origin"`
}

func verifySendGrid(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifySendGridSignature(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var events []sendgridEvent
	if err := json.Unmarshal(req.GetBody(), &events); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	notices := make([]*v1.DeliveryNotice, len(events))
	for i := range events {
		notices[i] = events[i].notice()
	}
	return verifiedFeedback(notices...)
}

// verifySendGridSignature checks the ECDSA signature over the timestamp and the raw body with the
// public key of the webhook, a base64 DER key.
func verifySendGridSignature(req *v1.VerifyCallbackRequest) bool {
	timestamp := callbackHeader(req, "X-Twilio-Email-Event-Webhook-Timestamp")
	signature, err := base64.StdEncoding.DecodeString(callbackHeader(req, "X-Twilio-Email-Event-Webhook-Signature"))
	if err != nil || !fresh(timestamp, sendgridMaxAge, sendgridMaxAhead) {
		return false
	}
	digest := sha256.Sum256(append([]byte(timestamp), req.GetBody()...))
	for _, encoded := range []string{req.GetCredentials()["verificationKey"], req.GetCredentials()["previousVerificationKey"]} {
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil {
			continue
		}
		parsed, err := x509.ParsePKIXPublicKey(der)
		if key, ok := parsed.(*ecdsa.PublicKey); err == nil && ok && ecdsa.VerifyASN1(key, digest[:], signature) {
			return true
		}
	}
	return false
}

var enhancedStatus = regexp.MustCompile(`^[245]\.(0|[1-9]\d{0,2})\.(0|[1-9]\d{0,2})$`)

func (e *sendgridEvent) notice() *v1.DeliveryNotice {
	details := &v1.EmailDeliveryDetails{TestSend: e.Origin == "test"}
	n := &v1.DeliveryNotice{EventId: e.ID, Destination: e.Email, MessageId: bracketedID(e.SMTPID), Email: details}
	switch e.Event {
	case "delivered":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "deferred":
		n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED, cmp.Or(e.Response, e.Reason)
	case "dropped":
		n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, e.Reason
	case "bounce":
		// "blocked" is a temporary refusal; only "bounce" says the address does not take mail.
		n.Status, details.HardBounce, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, e.Type == "bounce", e.Reason
		if enhancedStatus.MatchString(e.Status) {
			details.EnhancedStatusCode = e.Status
		}
	case "spamreport":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	default:
		return nil
	}
	return n
}
