package infobip

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

// result is one entry of a delivery report, which has a status, or of an inbound message, which has
// none.
type result struct {
	MessageID string  `json:"messageId"`
	From      string  `json:"from"`
	To        string  `json:"to"`
	Text      *string `json:"text"`
	Status    *status `json:"status"`
	Error     struct {
		ID   int32  `json:"id"`
		Name string `json:"name"`
	} `json:"error"`
}

func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	if !validSignature(req) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var body struct {
		Results []result `json:"results"`
	}
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &body) != nil || body.Results == nil {
		return malformed, nil
	}

	var notices []*v1.DeliveryNotice
	var updates []*v1.SMSUpdate
	sender := strings.TrimPrefix(req.GetSettings()["from"], "+")
	for _, entry := range body.Results {
		switch {
		case entry.Status != nil:
			verdict, final := deliveryStatus(*entry.Status)
			if !final {
				continue
			}
			if !messageID.MatchString(entry.MessageID) || !number.MatchString(entry.To) {
				return malformed, nil
			}
			notice := &v1.DeliveryNotice{
				EventId: entry.MessageID + "/" + entry.Status.Name, MessageId: entry.MessageID, Status: verdict,
				Destination: "+" + strings.TrimPrefix(entry.To, "+"),
			}
			if verdict == v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED {
				notice.FailureKind = deliveryFailure(entry.Error.Name, entry.Status.Name)
				if entry.Error.ID > 0 {
					notice.Code = strconv.Itoa(int(entry.Error.ID))
				}
			}
			notices = append(notices, notice)
		case entry.Text != nil:
			// One subscription can carry the replies to every number of the account.
			if sender == "" || strings.TrimPrefix(entry.To, "+") != sender {
				continue
			}
			if !messageID.MatchString(entry.MessageID) || !number.MatchString(entry.From) {
				return malformed, nil
			}
			updates = append(updates, &v1.SMSUpdate{
				EventId: entry.MessageID, MessageId: entry.MessageID,
				Destination: "+" + strings.TrimPrefix(entry.From, "+"), Text: *entry.Text,
			})
		default:
			return malformed, nil
		}
	}

	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	switch {
	// Infobip reports each event type by itself, and a response carries one of them.
	case notices != nil && updates != nil:
		return malformed, nil
	case notices != nil:
		response.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: notices}}
	case updates != nil:
		response.Result = &v1.VerifyCallbackResponse_SmsUpdates{SmsUpdates: &v1.SMSUpdates{Updates: updates}}
	}
	return response, nil
}

// validSignature checks the HMAC-SHA256 of the raw body. Infobip does not document how it writes
// the digest, so both usual encodings of it are accepted, with or without the algorithm's prefix.
func validSignature(req *v1.VerifyCallbackRequest) bool {
	for _, encoding := range []webhookhmac.Encoding{webhookhmac.Hex, webhookhmac.Base64} {
		for _, prefix := range []string{"", "sha256="} {
			scheme := webhookhmac.Scheme{SignatureHeader: "X-Hub-Signature", Encoding: encoding, Prefix: prefix, Input: webhookhmac.Body}
			if scheme.Verify(req, req.GetCredentials()["webhookSecret"], time.Time{}) {
				return true
			}
		}
	}
	return false
}

// deliveryStatus tells what a report says of the message, and false for a status that is not final or
// that says the outcome is unknown.
func deliveryStatus(s status) (v1.DeliveryStatus, bool) {
	switch s.Group {
	case "DELIVERED":
		return v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, s.Name == "DELIVERED_TO_HANDSET"
	case "UNDELIVERABLE", "EXPIRED", "REJECTED":
		// A duplicate's rejection describes the retry, not the message.
		return v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED,
			s.Name != "EXPIRED_DLR_UNKNOWN" && s.Name != "REJECTED_DUPLICATE_MESSAGE_ID"
	default:
		return v1.DeliveryStatus_DELIVERY_STATUS_UNSPECIFIED, false
	}
}

// deliveryFailure classifies the error of a report, or its status when the error says nothing.
// https://www.infobip.com/docs/essentials/response-status-and-error-codes
func deliveryFailure(errorName, statusName string) v1.FailureKind {
	switch errorName {
	case "EC_CONTENT_BLOCKED":
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case "EC_UNKNOWN_SUBSCRIBER", "EC_DEACTIVATED_LIST":
		return v1.FailureKind_FAILURE_KIND_DEAD_NUMBER
	case "EC_INVALID_DESTINATION_ADDRESS", "EC_INVALID_REQUEST_DESTINATION", "EC_BLACKLISTED_DESTINATIONADDRESS",
		"EC_DEST_ADDRESS_BLACKLISTED", "EC_DESTINATION_NOT_SMS_PROVISIONED":
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case "EC_MSG_TEXT_TOO_LONG", "EC_REJECTED_SPAM_BY_OPERATOR", "EC_CONTENT_BLOCKED_BY_OPERATOR":
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case "EC_INVALID_SOURCE_ADDRESS", "EC_CAMPAIGNID_NOT_PROVISIONED", "EC_ACCOUNT_ACCESS_DENIED",
		"EC_SC_NOT_PROVISIONED", "EC_TF_NUMBER_NOT_VERIFIED":
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case "EC_LIMIT_REACHED", "EC_QUOTA_REACHED", "EC_DESTINATION_FLOODING":
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case "EC_MONTHLY_LIMIT_REACHED":
		return v1.FailureKind_FAILURE_KIND_QUOTA
	default:
		return statusFailure(statusName)
	}
}
