package telnyx

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Telnyx asks receivers to reject a webhook signed more than five minutes ago.
const tolerance = 5 * time.Minute

type party struct {
	PhoneNumber string `json:"phone_number"`
	Status      string `json:"status"`
}

type event struct {
	Data struct {
		Type    string `json:"event_type"`
		Payload struct {
			ID        string  `json:"id"`
			Direction string  `json:"direction"`
			Profile   string  `json:"messaging_profile_id"`
			Text      string  `json:"text"`
			From      party   `json:"from"`
			To        []party `json:"to"`
			Errors    []struct {
				Code string `json:"code"`
			} `json:"errors"`
		} `json:"payload"`
	} `json:"data"`
}

func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	if !validSignature(req, time.Now()) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var received event
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &received) != nil || received.Data.Type == "" {
		return malformed, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	payload := received.Data.Payload
	switch received.Data.Type {
	case "message.finalized":
		if len(payload.To) != 1 {
			return malformed, nil
		}
		status := payload.To[0].Status
		notice := &v1.DeliveryNotice{}
		switch status {
		case "delivered":
			notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		case "sending_failed", "delivery_failed", "expired":
			notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
			code := 0
			if len(payload.Errors) > 0 {
				code = numericCode(payload.Errors[0].Code)
			}
			notice.FailureKind = deliveryFailure(code)
			if code != 0 {
				notice.Code = strconv.Itoa(code)
			}
		default:
			// delivery_unconfirmed says neither that the message arrived nor that it did not.
			return response, nil
		}
		if !uuid.MatchString(payload.ID) || !phone.MatchString(payload.To[0].PhoneNumber) {
			return malformed, nil
		}
		notice.MessageId = payload.ID
		notice.EventId = payload.ID + "/" + status
		notice.Destination = payload.To[0].PhoneNumber
		response.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{notice}}}
	case "message.received":
		if payload.Direction != "inbound" || !forSender(req.GetSettings(), payload.Profile, payload.To) {
			return response, nil
		}
		if !uuid.MatchString(payload.ID) || payload.From.PhoneNumber == "" || len(payload.From.PhoneNumber) > 64 {
			return malformed, nil
		}
		response.Result = &v1.VerifyCallbackResponse_SmsUpdates{SmsUpdates: &v1.SMSUpdates{Updates: []*v1.SMSUpdate{{
			EventId: payload.ID, MessageId: payload.ID, Destination: payload.From.PhoneNumber, Text: payload.Text,
		}}}}
	}
	return response, nil
}

// forSender tells whether an inbound message answers the sender: it reached the sender's number, or
// the messaging profile the sender sends through, where Telnyx also keeps its STOP block rules.
func forSender(settings map[string]string, profile string, to []party) bool {
	from := settings["from"]
	switch settings["senderKind"] {
	case senderNumber:
		return slices.ContainsFunc(to, func(p party) bool { return p.PhoneNumber == from })
	case senderProfile:
		return strings.EqualFold(profile, from)
	case senderAlphanumeric:
		return strings.EqualFold(profile, settings["messagingProfileId"])
	default:
		return false
	}
}

// validSignature checks Telnyx's Ed25519 signature of the timestamp, a bar and the raw body.
func validSignature(req *v1.VerifyCallbackRequest, now time.Time) bool {
	var signatures, timestamps [][]byte
	for _, header := range req.GetHeaders() {
		switch {
		case strings.EqualFold(header.GetName(), "Telnyx-Signature-Ed25519"):
			signatures = append(signatures, header.GetValues()...)
		case strings.EqualFold(header.GetName(), "Telnyx-Timestamp"):
			timestamps = append(timestamps, header.GetValues()...)
		}
	}
	key, err := base64.StdEncoding.DecodeString(req.GetCredentials()["publicKey"])
	if err != nil || len(key) != ed25519.PublicKeySize || len(signatures) != 1 || len(timestamps) != 1 {
		return false
	}
	seconds, err := strconv.ParseInt(string(timestamps[0]), 10, 64)
	if err != nil || now.Sub(time.Unix(seconds, 0)).Abs() > tolerance {
		return false
	}
	signature, err := base64.StdEncoding.DecodeString(string(signatures[0]))
	if err != nil {
		return false
	}
	signed := append(append(slices.Clone(timestamps[0]), '|'), req.GetBody()...)
	return ed25519.Verify(key, signed, signature)
}

// deliveryFailure classifies the error code of a delivery report. 40300 stays unclassified here:
// Telnyx documents it as a STOP block of a send and, in a delivery report, as an unreachable number.
func deliveryFailure(code int) v1.FailureKind {
	switch code {
	case 40001, 40012:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case 40002, 40009, 40015, 40017, 40322:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case 40003, 40010, 40013, 40019, 40329, 40330:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case 40011, 40016, 40018, 40318:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
