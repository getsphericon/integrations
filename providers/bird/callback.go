package bird

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

// Bird signs by Standard Webhooks, with several signatures while a secret is rotated.
// https://bird.com/docs/guides/webhooks
var scheme = webhookhmac.Scheme{
	SignatureHeader: "webhook-signature", Encoding: webhookhmac.Base64, Prefix: "v1,", List: true,
	Input: webhookhmac.IDTimestampAndBody, IDHeader: "webhook-id", TimestampHeader: "webhook-timestamp",
	Tolerance: 5 * time.Minute,
}

// reason is the form of Bird's normalized failure reasons.
var reason = regexp.MustCompile(`^[a-z_]{1,64}$`)

type event struct {
	Type string `json:"type"`
	// Test marks a test send of the dashboard, which carries no data.
	Test bool `json:"test"`
	Data struct {
		SMSID       string `json:"sms_id"`
		From        string `json:"from"`
		To          string `json:"to"`
		CountryCode string `json:"country_code"`
		Text        string `json:"text"`
		Destination string `json:"destination"`
		Reason      string `json:"reason"`
		Error       struct {
			Code string `json:"code"`
		} `json:"error"`
	} `json:"data"`
}

// VerifyCallback returns the reports of every message of the workspace, whoever sent it: one
// endpoint carries them all. https://bird.com/docs/guides/sms/events
func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	secret, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.GetAccount().GetCredentials().GetValues()["webhookSecret"], "whsec_"))
	if err != nil || !scheme.Verify(req, string(secret), time.Now()) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var received event
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &received) != nil || received.Type == "" {
		return malformed, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if received.Test {
		return response, nil
	}
	// The signature covers this header, which keeps its value across retries.
	var eventID string
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), scheme.IDHeader) {
			eventID = string(header.GetValues()[0])
		}
	}
	data := received.Data
	events := &v1.SMSEvents{}
	switch received.Type {
	// An undelivered message ended its attempt: Bird does not retry it, so it is not delayed. A later
	// sms.delivered arrives as an event of its own and replaces it.
	// https://bird.com/docs/guides/sms/delivery-errors
	case "sms.delivered", "sms.undelivered", "sms.failed", "sms.rejected", "sms.expired":
		if !messageID.MatchString(data.SMSID) || !phone.MatchString(data.To) {
			return malformed, nil
		}
		notice := &v1.DeliveryNotice{
			EventId: eventID, MessageId: data.SMSID, Destination: data.To,
			Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
		}
		if received.Type != "sms.delivered" {
			notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
			notice.FailureKind = deliveryFailure(data.Error.Code)
			if reason.MatchString(data.Error.Code) {
				notice.Code = data.Error.Code
			}
		}
		events.Notices = []*v1.DeliveryNotice{notice}
	case "sms.received":
		if !messageID.MatchString(data.SMSID) || data.From == "" || len(data.From) > 64 {
			return malformed, nil
		}
		events.Updates = []*v1.SMSUpdate{{
			EventId: eventID, MessageId: data.SMSID, Destination: data.From, Country: data.CountryCode, Text: data.Text,
		}}
	case "sms_suppression.created":
		// A manual suppression is the customer's own entry, not the person's opt-out.
		if data.Reason != "keyword_stop" && data.Reason != "carrier_opted_out" {
			return response, nil
		}
		if !phone.MatchString(data.Destination) {
			return malformed, nil
		}
		events.Updates = []*v1.SMSUpdate{{EventId: eventID, Destination: data.Destination, OptedOut: true}}
	default:
		return response, nil
	}
	response.Result = &v1.VerifyCallbackResponse_Sms{Sms: events}
	return response, nil
}

// deliveryFailure classifies Bird's normalized reason. An unreachable handset stays unclassified,
// since it may be reached later.
// https://bird.com/docs/guides/sms/delivery-errors
func deliveryFailure(code string) v1.FailureKind {
	switch code {
	case "invalid_destination", "landline_unreachable":
		return v1.FailureKind_FAILURE_KIND_DEAD_NUMBER
	case "blocked_by_recipient":
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case "recipient_opted_out":
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case "content_rejected", "blocked_by_carrier":
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case "sender_unregistered", "workspace_suspended":
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case "insufficient_balance":
		return v1.FailureKind_FAILURE_KIND_QUOTA
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
