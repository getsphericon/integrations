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
	"github.com/getsphericon/integrations/webhookhmac"
)

// SendGrid retries a callback for up to 24 hours
// (https://www.twilio.com/docs/sendgrid/for-developers/tracking-events/getting-started-event-webhook)
// and does not say whether a retry is signed anew, so a first attempt's timestamp stays valid for
// that long and an hour of late processing.
const (
	sendgridMaxAge   = 25 * time.Hour
	sendgridMaxAhead = 5 * time.Minute

	sendgridTimestampHeader = "X-Twilio-Email-Event-Webhook-Timestamp"
	sendgridSignatureHeader = "X-Twilio-Email-Event-Webhook-Signature"
)

var sendgridStatuses = map[string]v1.DeliveryStatus{
	"delivered":  v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	"deferred":   v1.DeliveryStatus_DELIVERY_STATUS_DELAYED,
	"dropped":    v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	"bounce":     v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
	"spamreport": v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT,
}

type sendgridEvent struct {
	ID       string `json:"sg_event_id"`
	Email    string `json:"email"`
	SMTPID   string `json:"smtp-id"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Response string `json:"response"`
	// The group SendGrid puts a bounce's reason in.
	Classification string `json:"bounce_classification"`
	// Unique arguments come back as fields of the event.
	Origin string `json:"sphericon-origin"`
}

func verifySendGrid(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifySendGridSignature(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var events []json.RawMessage
	if err := json.Unmarshal(req.GetBody(), &events); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return batchFeedback(events, readSendGridEvent)
}

// readSendGridEvent answers with no notice for an event there is nothing to report about, and false
// for one that cannot be read.
func readSendGridEvent(raw json.RawMessage) (*v1.DeliveryNotice, bool) {
	name, ok := eventName(raw)
	status, reported := sendgridStatuses[name]
	if !ok || !reported {
		return nil, ok
	}
	var event sendgridEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, false
	}
	notice := event.notice(status)
	return notice, addressed(notice)
}

// verifySendGridSignature checks the ECDSA signature over the timestamp and the raw body with the
// public key of the webhook, a base64 DER key.
func verifySendGridSignature(req *v1.VerifyCallbackRequest) bool {
	timestamp := webhookhmac.Header(req, sendgridTimestampHeader)
	signature, err := base64.StdEncoding.DecodeString(webhookhmac.Header(req, sendgridSignatureHeader))
	if err != nil || !fresh(timestamp, sendgridMaxAge, sendgridMaxAhead) {
		return false
	}
	digest := sha256.Sum256(append([]byte(timestamp), req.GetBody()...))
	credentials := req.GetAccount().GetCredentials().GetValues()
	for _, encoded := range []string{credentials["verificationKey"], credentials["previousVerificationKey"]} {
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

func (e *sendgridEvent) notice(status v1.DeliveryStatus) *v1.DeliveryNotice {
	details := &v1.EmailDeliveryDetails{TestSend: e.Origin == "test"}
	n := &v1.DeliveryNotice{EventId: e.ID, Destination: e.Email, MessageId: bracketedID(e.SMTPID), Status: status, Email: details}
	switch status {
	case v1.DeliveryStatus_DELIVERY_STATUS_DELAYED:
		details.Reason = cmp.Or(e.Response, e.Reason)
	case v1.DeliveryStatus_DELIVERY_STATUS_DROPPED:
		details.Reason = e.Reason
	case v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED:
		// "blocked" is a temporary refusal. A "bounce" can be one for the sender's reputation or the
		// content too, so only one about the address, or about nothing named, is hard.
		// (https://www.twilio.com/docs/sendgrid/ui/analytics-and-reporting/bounce-and-block-classifications)
		details.Reason = e.Reason
		details.HardBounce = e.Type == "bounce" && (e.Classification == "" || e.Classification == "Invalid Address")
		if enhancedStatus.MatchString(e.Status) {
			details.EnhancedStatusCode = e.Status
		}
	}
	return n
}
