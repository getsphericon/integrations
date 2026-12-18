package smtp

import (
	"cmp"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type postmarkRecord struct {
	RecordType  string         `json:"RecordType"`
	Type        string         `json:"Type"`
	ID          json.Number    `json:"ID"`
	MessageID   string         `json:"MessageID"`
	Email       string         `json:"Email"`
	Recipient   string         `json:"Recipient"`
	From        string         `json:"From"`
	Details     string         `json:"Details"`
	Description string         `json:"Description"`
	Metadata    map[string]any `json:"Metadata"`
}

func verifyPostmark(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	header := make(http.Header)
	for _, field := range req.GetHeaders() {
		if strings.EqualFold(field.GetName(), "Authorization") {
			for _, value := range field.GetValues() {
				header.Add("Authorization", string(value))
			}
		}
	}
	user, pass, ok := (&http.Request{Header: header}).BasicAuth()
	credentials := req.GetCredentials()
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(credentials["user"]))
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(credentials["password"])) |
		subtle.ConstantTimeCompare([]byte(pass), []byte(credentials["previousPassword"]))
	if !ok || user == "" || pass == "" || userOK&passOK != 1 {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var record postmarkRecord
	if err := json.Unmarshal(req.GetBody(), &record); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return verifiedFeedback(record.notice())
}

var postmarkSoftStatus = map[string]string{"SoftBounce": "4.2.0", "DnsError": "4.4.0", "Blocked": "4.7.0", "DMARCPolicy": "4.7.0"}

func (r *postmarkRecord) notice() *v1.DeliveryNotice {
	details := &v1.EmailDeliveryDetails{
		SendingDomain: senderDomain(r.From),
		Reason:        cmp.Or(r.Details, r.Description),
	}
	n := &v1.DeliveryNotice{
		EventId: cmp.Or(r.ID.String(), r.MessageID), Destination: cmp.Or(r.Email, r.Recipient),
		MessageId: r.MessageID, Email: details,
	}
	for key, value := range r.Metadata {
		text, ok := value.(string)
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "sphericon-origin":
			details.TestSend = text == "test"
		case "sphericon-message-id":
			n.MessageId = cmp.Or(text, r.MessageID)
		}
	}
	switch r.RecordType {
	case "SpamComplaint":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	case "Delivery":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "Bounce":
		switch r.Type {
		case "HardBounce", "BadEmailAddress":
			n.Status, details.HardBounce = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, true
		case "Transient":
			n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
		case "SoftBounce", "DnsError", "Blocked", "DMARCPolicy", "Unknown":
			n.Status, details.EnhancedStatusCode = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, postmarkSoftStatus[r.Type]
		default:
			return nil
		}
	default:
		return nil
	}
	return n
}
