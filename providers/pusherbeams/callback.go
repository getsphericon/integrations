package pusherbeams

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const signatureHeader = "Webhook-Signature"

// Beams signs the raw body with HMAC-SHA1 and offers nothing stronger.
// https://pusher.com/docs/beams/concepts/webhooks/
var signature = webhookhmac.Scheme{SignatureHeader: signatureHeader, Hash: webhookhmac.SHA1}

// tolerance bounds the age of metadata.created_at, which the signature covers. The documented retries
// end under eight minutes after the first attempt, so an hour keeps them all even if each repeats the
// first one's time. https://pusher.com/docs/beams/concepts/webhooks/
const tolerance = time.Hour

// createdAt is the form of the documented example, 2019-03-11T10:42:16+0000.
const createdAt = "2006-01-02T15:04:05Z0700"

type webhook struct {
	Payload struct {
		PublishID    string   `json:"publish_id"`
		UserID       string   `json:"user_id"`
		NoDevices    []string `json:"users_no_devices"`
		NotAtGateway []string `json:"users_gateway_failed"`
	} `json:"payload"`
	Metadata struct {
		CreatedAt string `json:"created_at"`
		EventType string `json:"event_type"`
		EventID   string `json:"event_id"`
	} `json:"metadata"`
}

func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	unauthentic := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	if !signature.Verify(req, req.GetAccount().GetCredentials().GetValues()["webhookSecret"], time.Time{}) {
		return unauthentic, nil
	}
	var received webhook
	if !utf8.Valid(req.GetBody()) || json.Unmarshal(req.GetBody(), &received) != nil || received.Metadata.EventType == "" {
		return malformed, nil
	}
	created, err := time.Parse(createdAt, received.Metadata.CreatedAt)
	if err != nil {
		return malformed, nil
	}
	if time.Since(created).Abs() > tolerance {
		return unauthentic, nil
	}

	var notices []*v1.DeliveryNotice
	named := 0
	// A user that cannot be read is left out, so that the others of the event are not lost.
	add := func(user string, status v1.DeliveryStatus, kind v1.FailureKind, code string) {
		named++
		publish, event := received.Payload.PublishID, received.Metadata.EventID
		if !publishID.MatchString(publish) || event == "" || user == "" || len(user) > maxUserID {
			return
		}
		// One event can name several users.
		notices = append(notices, &v1.DeliveryNotice{
			EventId: event + "/" + user, MessageId: publish, Status: status, Destination: user, FailureKind: kind, Code: code,
		})
	}
	switch received.Metadata.EventType {
	// Being handed to Apple's or Google's gateway, users_delivered_to_gateway, is not delivery.
	case "v1.PublishToUsersAttempt":
		for _, user := range received.Payload.NoDevices {
			add(user, v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, v1.FailureKind_FAILURE_KIND_DESTINATION, "users_no_devices")
		}
		for _, user := range received.Payload.NotAtGateway {
			add(user, v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, "users_gateway_failed")
		}
	case "v1.UserNotificationAcknowledgement":
		add(received.Payload.UserID, v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, "")
	case "v1.UserNotificationOpen":
		add(received.Payload.UserID, v1.DeliveryStatus_DELIVERY_STATUS_CLICKED, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, "")
	}
	if named > 0 && len(notices) == 0 {
		return malformed, nil
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if len(notices) != 0 {
		response.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: notices}}
	}
	return response, nil
}
