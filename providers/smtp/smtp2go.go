package smtp

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const smtp2goOriginHeader = "X-Sphericon-Origin"

// SMTP2GO reports no delay: "processed" covers a message still being tried and one not tried yet
// (https://developers.smtp2go.com/docs/webhooks-overview).
var smtp2goStatuses = map[string]v1.DeliveryStatus{
	"delivered": v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
	"bounce":    v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED,
	"reject":    v1.DeliveryStatus_DELIVERY_STATUS_DROPPED,
	"spam":      v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT,
}

// SMTP2GO signs nothing, so a callback is held to the username and password of its webhook.
func verifySMTP2GO(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	if !verifyBasicAuth(req) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	event, err := smtp2goFields(req.GetBody())
	if err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	status, reported := smtp2goStatuses[event["event"]]
	if !reported {
		if event["event"] == "" {
			return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
		}
		return verifiedFeedback()
	}
	notice := smtp2goNotice(event, status)
	if !addressed(notice) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	return verifiedFeedback(notice)
}

// smtp2goFields reads the parameters of an event, which a webhook posts as a form unless it is set
// to JSON. SMTP2GO publishes no example of either, so a JSON value may be a string or a number, and
// a name is taken in any case, as the name of an echoed email header has no fixed one.
func smtp2goFields(body []byte) (map[string]string, error) {
	fields := map[string]string{}
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		form, err := url.ParseQuery(string(body))
		for name := range form {
			fields[strings.ToLower(name)] = form.Get(name)
		}
		return fields, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(body, &object); err != nil {
		return nil, err
	}
	for name, raw := range object {
		var text string
		var number json.Number
		if json.Unmarshal(raw, &text) != nil && json.Unmarshal(raw, &number) == nil {
			text = number.String()
		}
		fields[strings.ToLower(name)] = text
	}
	return fields, nil
}

// smtp2goEventID names an event by what a retry repeats. SMTP2GO's "id" is the webhook's.
func smtp2goEventID(event map[string]string) string {
	at := cmp.Or(event["time"], event["sendtime"])
	if at == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{event["event"], at, event["email_id"], event["rcpt"]}, "\n")))
	return hex.EncodeToString(sum[:])
}

func smtp2goNotice(event map[string]string, status v1.DeliveryStatus) *v1.DeliveryNotice {
	return &v1.DeliveryNotice{
		EventId: smtp2goEventID(event), Destination: event["rcpt"], Status: status,
		MessageId: bracketedID(event["message-id"]),
		Email: &v1.EmailDeliveryDetails{
			SendingDomain: senderDomain(event["from_address"]),
			Reason:        cmp.Or(event["message"], event["context"]),
			HardBounce:    status == v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED && event["bounce"] == "hard",
			TestSend:      event[strings.ToLower(smtp2goOriginHeader)] == "test",
		},
	}
}
