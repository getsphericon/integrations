package sinch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// https://developers.sinch.com/docs/conversation/callbacks#hmac
const (
	signatureHeader = "X-Sinch-Webhook-Signature"
	nonceHeader     = "X-Sinch-Webhook-Signature-Nonce"
	timestampHeader = "X-Sinch-Webhook-Signature-Timestamp"
)

// Neither the docs nor the SDKs name a tolerance for the signed time. Sinch retries a callback with
// growing intervals for a period it does not state, and does not say whether a retry is signed
// anew, so the first attempt's time must stay valid through the retries: a day bounds a replay
// without losing a late opt-out. maxAhead is for a caller's clock that runs behind.
const (
	maxAge   = 24 * time.Hour
	maxAhead = 5 * time.Minute
)

type identity struct {
	Channel  string `json:"channel"`
	Identity string `json:"identity"`
}

type event struct {
	AppID     string `json:"app_id"`
	EventTime string `json:"event_time"`
	Report    *struct {
		MessageID string   `json:"message_id"`
		Status    string   `json:"status"`
		Recipient identity `json:"channel_identity"`
		Reason    struct {
			Code string `json:"code"`
		} `json:"reason"`
	} `json:"message_delivery_report"`
	Message *struct {
		ID        string   `json:"id"`
		Direction string   `json:"direction"`
		Sender    identity `json:"channel_identity"`
		Content   struct {
			Text struct {
				Text string `json:"text"`
			} `json:"text_message"`
		} `json:"contact_message"`
	} `json:"message"`
	OptOut *struct {
		RequestID string `json:"request_id"`
		Channel   string `json:"channel"`
		Identity  string `json:"identity"`
		Status    string `json:"status"`
	} `json:"opt_out_notification"`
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
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &received) != nil || received.AppID == "" {
		return malformed, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	events := &v1.SMSEvents{}
	// The app may carry other channels too, whose events are not this adapter's.
	switch {
	case received.Report != nil && received.Report.Recipient.Channel == channel:
		report := received.Report
		notice := &v1.DeliveryNotice{}
		switch report.Status {
		case "DELIVERED":
			notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		case "FAILED":
			notice.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
			notice.FailureKind = deliveryFailure(report.Reason.Code)
			if reasonCode.MatchString(report.Reason.Code) {
				notice.Code = report.Reason.Code
			}
		default:
			return response, nil
		}
		destination, ok := international(report.Recipient.Identity)
		if !ok || !messageID.MatchString(report.MessageID) {
			return malformed, nil
		}
		notice.MessageId, notice.Destination = report.MessageID, destination
		notice.EventId = report.MessageID + "/" + report.Status
		events.Notices = []*v1.DeliveryNotice{notice}
	case received.Message != nil && received.Message.Sender.Channel == channel && received.Message.Direction == "TO_APP":
		reply := received.Message
		from, ok := international(reply.Sender.Identity)
		if !ok || !messageID.MatchString(reply.ID) {
			return malformed, nil
		}
		// The recipient is not compared: one webhook serves every number of the app, and a reply that
		// asks to stop must not be lost.
		events.Updates = []*v1.SMSUpdate{{EventId: reply.ID, MessageId: reply.ID, Destination: from, Text: reply.Content.Text.Text}}
	case received.OptOut != nil && received.OptOut.Channel == channel && received.OptOut.Status == "OPT_OUT_SUCCEEDED":
		optOut := received.OptOut
		from, ok := international(optOut.Identity)
		if !ok {
			return malformed, nil
		}
		id := optOut.RequestID
		if id == "" {
			// A digest, so that the id holds no phone number.
			sum := sha256.Sum256([]byte(from + "/" + received.EventTime))
			id = hex.EncodeToString(sum[:])
		}
		events.Updates = []*v1.SMSUpdate{{EventId: "opt-out/" + id, Destination: from, OptedOut: true}}
	default:
		return response, nil
	}
	response.Result = &v1.VerifyCallbackResponse_Sms{Sms: events}
	return response, nil
}

// international writes a number with the plus sign, which Sinch may leave out. A sender that is not
// a number is kept as it is, so that its reply is not lost.
func international(number string) (string, bool) {
	if number == "" || len(number) > 64 {
		return "", false
	}
	if digits.MatchString(number) {
		return "+" + strings.TrimPrefix(number, "+"), true
	}
	return number, true
}

// validSignature checks the base64 HMAC-SHA256 of the raw body, the nonce and the timestamp, joined
// by dots.
func validSignature(req *v1.VerifyCallbackRequest, now time.Time) bool {
	header := func(name string) string {
		var values [][]byte
		for _, header := range req.GetHeaders() {
			if strings.EqualFold(header.GetName(), name) {
				values = append(values, header.GetValues()...)
			}
		}
		if len(values) != 1 {
			return ""
		}
		return string(values[0])
	}
	key := req.GetAccount().GetCredentials().GetValues()["webhookSecret"]
	nonce, timestamp := header(nonceHeader), header(timestampHeader)
	signature, err := base64.StdEncoding.DecodeString(header(signatureHeader))
	if key == "" || nonce == "" || err != nil {
		return false
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	if age := now.Sub(time.Unix(seconds, 0)); age > maxAge || age < -maxAhead {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(req.GetBody())
	_, _ = mac.Write([]byte("." + nonce + "." + timestamp))
	return hmac.Equal(signature, mac.Sum(nil))
}

// reasonCode is the shape of a reason code, which alone of a report's reason is safe to keep.
var reasonCode = regexp.MustCompile(`^[A-Z_]{1,64}$`)

// deliveryFailure classifies the reason of a failed delivery. A code that does not prove an opt-out,
// or says only that the channel refused, stays unclassified.
// https://developers.sinch.com/docs/conversation/callbacks
func deliveryFailure(code string) v1.FailureKind {
	switch code {
	case "RECIPIENT_INVALID_CHANNEL_IDENTITY", "RECIPIENT_NOT_REACHABLE":
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case "DELIVERY_REJECTED_DUE_TO_POLICY":
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case "RATE_LIMITED":
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case "CHANNEL_BAD_CONFIGURATION", "NO_PERMISSION":
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case "BAD_REQUEST":
		return v1.FailureKind_FAILURE_KIND_VALIDATION
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
