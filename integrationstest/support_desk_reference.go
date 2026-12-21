package integrationstest

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ReferenceSupportDesk adds signed references and account-bound reads to the support desk.
type ReferenceSupportDesk struct {
	HistorySupportDesk
	OccurredAt      time.Time
	ReadAt          time.Time
	ReadUnavailable func() bool
}

func (d ReferenceSupportDesk) Manifest() *v1.ProviderManifest {
	manifest := d.HistorySupportDesk.Manifest()
	manifest.DataSource.ReceiveEvents.NotificationReferences = true
	return manifest
}

type deskReference struct {
	Delivery string `json:"delivery_id"`
	ID       string `json:"reference_id"`
}

func (d ReferenceSupportDesk) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	var ref deskReference
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &ref) != nil || ref.ID == "" {
		return d.HistorySupportDesk.VerifyCallback(ctx, req)
	}
	address, err := url.Parse(req.GetUrl())
	secret := req.GetSettings()["secret"]
	var values [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), supportDeskSignatureHeader) {
			values = append(values, header.GetValues()...)
		}
	}
	if err != nil || secret == "" || len(values) != 1 ||
		!hmac.Equal(values[0], supportDeskSignature(secret, req.GetMethod(), address.RawQuery, req.GetBody())) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			DeliveryId: ref.Delivery, NotificationReference: &v1.NotificationReference{Kind: "ticket-closed", Id: ref.ID},
		}},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusNoContent},
	}, nil
}

// SupportDeskReference supplies a signed callback containing only a ticket notification.
func SupportDeskReference(secret, deliveryID, referenceID string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(deskReference{Delivery: deliveryID, ID: referenceID})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

func (d ReferenceSupportDesk) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	account, err := d.CheckConnection(ctx, &v1.CheckConnectionRequest{Credentials: req.GetCredentials()})
	if err != nil {
		return nil, err
	}
	if ref.GetId() == "closed" || account.GetAccountId() == "" || req.GetAccountId() != account.GetAccountId() {
		return ignoredReference(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	}
	if ref.GetId() == "missing" || ref.GetKind() != "ticket-closed" {
		return ignoredReference(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	if ref.GetId() == "outage" || (d.ReadUnavailable != nil && d.ReadUnavailable()) {
		return nil, errors.New("example support desk unavailable")
	}
	claims, err := json.Marshal(map[string]string{"email": d.PersonEmail})
	if err != nil {
		return nil, err
	}
	track := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: ref.GetId(), OccurredAt: timestamppb.New(d.OccurredAt),
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Ticket Closed", PropertiesJson: []byte(`{"state":"closed"}`)}},
	}
	if ref.GetId() == "current" {
		track.PropertiesAsOf = timestamppb.New(d.ReadAt)
		track.GetTrack().PropertiesJson = []byte(`{"state":"reopened"}`)
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: ref.GetId(), UserId: "notification-person",
			OccurredAt: timestamppb.New(d.OccurredAt),
			Operation:  &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claims}},
		},
		track,
	}}}}, nil
}

func ignoredReference(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}
