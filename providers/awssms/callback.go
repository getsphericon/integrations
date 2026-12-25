package awssms

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/sns"
)

// The signed timestamp is the publication's, not the attempt's. SNS retries an HTTPS endpoint for
// an hour at most and may run late, so a day loses no retry.
// https://docs.aws.amazon.com/sns/latest/dg/sns-message-delivery-retries.html
const tolerance = 24 * time.Hour

var errCertificateUnavailable = errors.New("SNS signing certificate unavailable")

// Certificates returns the signing certificate of an SNS message at an already host-checked URL.
type Certificates = sns.Certificates

// WithCertificates injects a certificate source for controlled fixtures.
func (a *Adapter) WithCertificates(certs Certificates) *Adapter {
	copy := *a
	copy.sns = a.sns.WithCertificates(certs)
	return &copy
}

// published is the SNS Message of either kind the topic carries: a delivery event, which has an
// eventType, or a reply, which has an originationNumber.
// https://docs.aws.amazon.com/sms-voice/latest/userguide/configuration-sets-event-format.html
// https://docs.aws.amazon.com/sms-voice/latest/userguide/two-way-sms-payload.html
type published struct {
	EventType              string `json:"eventType"`
	Final                  bool   `json:"isFinal"`
	MessageID              string `json:"messageId"`
	DestinationPhoneNumber string `json:"destinationPhoneNumber"`
	Status                 string `json:"messageStatus"`

	OriginationNumber string `json:"originationNumber"`
	Body              string `json:"messageBody"`
	InboundMessageID  string `json:"inboundMessageId"`
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var message sns.Message
	if req.GetMethod() != http.MethodPost || len(req.GetBody()) > 1<<20 || json.Unmarshal(req.GetBody(), &message) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if err := a.sns.Verify(ctx, &message, req.GetCredentials()["topic"]); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, sns.ErrCertificateUnavailable) {
			return nil, errCertificateUnavailable
		}
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	signedAt, err := time.Parse(time.RFC3339, message.Timestamp)
	if err != nil || time.Since(signedAt).Abs() > tolerance {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	response := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	switch message.Type {
	case "SubscriptionConfirmation":
		response.Result = &v1.VerifyCallbackResponse_ConfirmationUrl{ConfirmationUrl: message.SubscribeURL}
	case "Notification":
		// The topic may carry plain text, such as a test message published by hand.
		if !json.Valid([]byte(message.Message)) {
			return response, nil
		}
		events, ok := read(message.MessageID, []byte(message.Message))
		if !ok {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE), nil
		}
		if events != nil {
			response.Result = &v1.VerifyCallbackResponse_Sms{Sms: events}
		}
	}
	return response, nil
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// read turns a published message into its facts, none for an event that records nothing. The event
// id is SNS's MessageId, which every retry repeats.
func read(eventID string, raw []byte) (*v1.SMSEvents, bool) {
	var p published
	if json.Unmarshal(raw, &p) != nil {
		return nil, false
	}
	switch {
	case p.EventType != "":
		// A configuration set can publish voice and MMS events to the same topic.
		if !strings.HasPrefix(p.EventType, "TEXT_") || !p.Final {
			return nil, true
		}
		notice := &v1.DeliveryNotice{
			EventId: eventID, MessageId: p.MessageID, Destination: p.DestinationPhoneNumber,
			Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, Code: p.Status,
		}
		switch p.Status {
		// Which of the two a country reports varies.
		case "DELIVERED", "SUCCESSFUL":
			notice.Status, notice.Code = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, ""
		case "INVALID", "BLOCKED", "PROTECT_BLOCKED":
			notice.FailureKind = v1.FailureKind_FAILURE_KIND_DESTINATION
		case "SPAM", "CARRIER_BLOCKED", "INVALID_MESSAGE":
			notice.FailureKind = v1.FailureKind_FAILURE_KIND_CONTENT
		case "UNROUTABLE":
			notice.FailureKind = v1.FailureKind_FAILURE_KIND_PERMISSION
		case "UNREACHABLE", "CARRIER_UNREACHABLE", "TTL_EXPIRED", "FAILED":
		default:
			// UNKNOWN says neither that the message arrived nor that it did not.
			return nil, true
		}
		if eventID == "" || p.MessageID == "" || !phone.MatchString(p.DestinationPhoneNumber) {
			return nil, false
		}
		return &v1.SMSEvents{Notices: []*v1.DeliveryNotice{notice}}, true
	case p.OriginationNumber != "":
		if eventID == "" || len(p.OriginationNumber) > 64 {
			return nil, false
		}
		// AWS publishes a STOP only for a number with self-managed opt-outs, and takes no opt-out then, so
		// the caller reads the keywords itself.
		// https://docs.aws.amazon.com/sms-voice/latest/userguide/opt-out-list-self-managed.html
		return &v1.SMSEvents{Updates: []*v1.SMSUpdate{{
			EventId: eventID, MessageId: p.InboundMessageID, Destination: p.OriginationNumber, Text: p.Body,
		}}}, true
	}
	return nil, true
}
