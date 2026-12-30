package smtp

import (
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// socketlabsIDTag starts the tag that carries a message's Message-ID.
const socketlabsIDTag = "sphericon-message-id:"

type socketlabsEvent struct {
	Type        string `json:"Type"`
	DateTime    string `json:"DateTime"`
	Address     string `json:"Address"`
	FromAddress string `json:"FromAddress"`
	// SocketLabs' own id for the message.
	MessageID      string `json:"MessageId"`
	MailingID      string `json:"MailingId"`
	Response       string `json:"Response"`
	Reason         string `json:"Reason"`
	BounceStatus   string `json:"BounceStatus"`
	DiagnosticCode string `json:"DiagnosticCode"`
	// A number in some of SocketLabs' examples and a string in others.
	FailureCode json.Number `json:"FailureCode"`
	FailureType string      `json:"FailureType"`
	Data        struct {
		Tags []string `json:"Tags"`
	} `json:"Data"`
}

// SocketLabs signs nothing: every callback carries the secret key of its webhook in the body, and
// holds one event (https://help.socketlabs.com/docs/event-webhooks-authentication-and-access).
func verifySocketLabs(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	var sent struct {
		SecretKey string `json:"SecretKey"`
	}
	if err := json.Unmarshal(req.GetBody(), &sent); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	credentials := req.GetAccount().GetCredentials().GetValues()
	matched := subtle.ConstantTimeCompare([]byte(sent.SecretKey), []byte(credentials["secretKey"])) |
		subtle.ConstantTimeCompare([]byte(sent.SecretKey), []byte(credentials["previousSecretKey"]))
	if sent.SecretKey == "" || matched != 1 {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var event socketlabsEvent
	if err := json.Unmarshal(req.GetBody(), &event); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	// A callback of no known type, as one sent to validate a webhook may be, reports nothing.
	notice := event.notice()
	if notice != nil && !addressed(notice) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	return verifiedFeedback(notice)
}

// eventID names an event by what a retry repeats, as SocketLabs gives an event no id.
func (e *socketlabsEvent) eventID() string {
	if e.DateTime == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{e.Type, e.DateTime, e.MessageID, e.Address}, "\n")))
	return hex.EncodeToString(sum[:])
}

func (e *socketlabsEvent) notice() *v1.DeliveryNotice {
	details := &v1.EmailDeliveryDetails{
		SendingDomain: senderDomain(e.FromAddress),
		TestSend:      e.MailingID == originTag+"test",
	}
	n := &v1.DeliveryNotice{Destination: e.Address, Email: details}
	switch e.Type {
	case "Delivered":
		n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, e.Response
	case "Deferred":
		n.Status, details.Reason = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED, e.Reason
	case "Complaint":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	case "Failed":
		code := e.FailureCode.String()
		// The 5000s are informational, an out-of-office reply among them: nothing failed
		// (https://help.socketlabs.com/docs/message-delivery-failure-codes).
		if len(code) == 4 && code[0] == '5' {
			return nil
		}
		details.Reason = cmp.Or(e.Reason, e.DiagnosticCode)
		details.EnhancedStatusCode = e.enhancedStatus()
		if e.FailureType == "Suppressed" {
			n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
		} else {
			n.Status, details.HardBounce = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, socketlabsHard(code, details.EnhancedStatusCode)
		}
	default:
		return nil
	}
	n.EventId = e.eventID()
	for _, tag := range e.Data.Tags {
		if id, ok := strings.CutPrefix(tag, socketlabsIDTag); ok {
			n.MessageId = bracketedID(id)
		}
	}
	return n
}

var replyStatus = regexp.MustCompile(`^\d{3}[ -]([245]\.\d{1,3}\.\d{1,3})\b`)

// enhancedStatus is the status of an asynchronous bounce, or the one a server's reply starts with.
func (e *socketlabsEvent) enhancedStatus() string {
	if enhancedStatus.MatchString(e.BounceStatus) {
		return e.BounceStatus
	}
	if match := replyStatus.FindStringSubmatch(e.Reason); match != nil {
		return match[1]
	}
	return ""
}

// The statuses that say an address does not exist (https://www.rfc-editor.org/rfc/rfc3463,
// https://www.rfc-editor.org/rfc/rfc7505 for 5.1.10).
var badAddressStatuses = []string{"5.1.1", "5.1.2", "5.1.3", "5.1.6", "5.1.10"}

// socketlabsHard reads the failure code and not the FailureType, which SocketLabs' own example of
// an address that does not exist gives as "Temporary"
// (https://help.socketlabs.com/docs/event-webhooks-events). The 2000s are invalid addresses; 9999
// is a failure SocketLabs did not classify.
func socketlabsHard(code, status string) bool {
	switch {
	case len(code) == 4 && code[0] == '2':
		return !strings.HasPrefix(status, "4.")
	case code == "9999":
		return slices.Contains(badAddressStatuses, status)
	}
	return false
}
