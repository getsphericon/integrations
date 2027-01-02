package smtp

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

// Resend signs its webhooks through Svix, which signs every attempt with its own time
// (https://docs.svix.com/receiving/verifying-payloads/how-manual).
var resendScheme = webhookhmac.Scheme{
	SignatureHeader: "svix-signature", Encoding: webhookhmac.Base64, Prefix: "v1,", List: true,
	Input: webhookhmac.IDTimestampAndBody, IDHeader: "svix-id", TimestampHeader: "svix-timestamp",
	Tolerance: 5 * time.Minute,
}

var resendID = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// resendEmailID is the id of the message in the reply that accepted it. Resend does not document
// the reply, so only a reply naming exactly one id is read.
func resendEmailID(reply string) string {
	if ids := resendID.FindAllString(reply, -1); len(ids) == 1 {
		return ids[0]
	}
	return ""
}

type resendWebhook struct {
	Type string `json:"type"`
	Data struct {
		EmailID string   `json:"email_id"`
		From    string   `json:"from"`
		To      []string `json:"to"`
		Bounce  struct {
			Type           string   `json:"type"`
			SubType        string   `json:"subType"`
			Message        string   `json:"message"`
			DiagnosticCode []string `json:"diagnosticCode"`
		} `json:"bounce"`
		Failed struct {
			Reason string `json:"reason"`
		} `json:"failed"`
		Suppressed struct {
			Message string `json:"message"`
		} `json:"suppressed"`
	} `json:"data"`
}

func verifyResend(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	verified := false
	credentials := req.GetAccount().GetCredentials().GetValues()
	for _, secret := range []string{credentials["signingSecret"], credentials["previousSigningSecret"]} {
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(secret), "whsec_"))
		verified = verified || err == nil && resendScheme.Verify(req, string(key), time.Now())
	}
	if !verified {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var webhook resendWebhook
	if err := json.Unmarshal(req.GetBody(), &webhook); err != nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	return verifiedFeedback(webhook.notices(webhookhmac.Header(req, "svix-id"))...)
}

// notices reports an event once for each recipient it names, under the id of the webhook message,
// which a retry keeps.
func (w *resendWebhook) notices(id string) []*v1.DeliveryNotice {
	var status v1.DeliveryStatus
	var hard bool
	var reason string
	switch w.Type {
	case "email.delivered":
		status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "email.complained":
		status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	case "email.delivery_delayed":
		status = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
	case "email.failed":
		status, reason = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, w.Data.Failed.Reason
	case "email.suppressed":
		status, reason = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, w.Data.Suppressed.Message
	case "email.bounced":
		bounce := w.Data.Bounce
		reason = bounce.Message
		if len(bounce.DiagnosticCode) > 0 {
			reason = bounce.DiagnosticCode[0]
		}
		reason = cmp.Or(reason, bounce.SubType)
		if bounce.SubType == "Suppressed" || bounce.SubType == "OnAccountSuppressionList" {
			status = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
		} else {
			status, hard = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, bounce.Type == "Permanent"
		}
	default:
		return nil
	}
	notices := make([]*v1.DeliveryNotice, len(w.Data.To))
	for i, recipient := range w.Data.To {
		eventID := id
		if i > 0 {
			eventID += ":" + strconv.Itoa(i)
		}
		notices[i] = &v1.DeliveryNotice{
			EventId: eventID, Destination: recipient, MessageId: w.Data.EmailID, Status: status,
			Email: &v1.EmailDeliveryDetails{HardBounce: hard, Reason: reason, SendingDomain: senderDomain(w.Data.From)},
		}
	}
	return notices
}
