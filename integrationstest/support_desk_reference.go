package integrationstest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ReferenceSupportDesk adds signed references and account-bound reads to the support desk.
type ReferenceSupportDesk struct {
	HistorySupportDesk
	OccurredAt      time.Time
	ReadAt          time.Time
	ReadUnavailable func() bool
	// ReadThrottled limits how often a ticket is read.
	ReadThrottled func() bool
}

func (d ReferenceSupportDesk) Provider() integrations.Provider {
	return integrations.Provider{Manifest: d.Manifest(), Callbacks: d, ImportStreams: d, Notifications: d, Connection: d}
}

func (d ReferenceSupportDesk) Manifest() *v1.ProviderManifest {
	manifest := d.HistorySupportDesk.Manifest()
	manifest.DataSource.ReceiveEvents.NotificationReferences = true
	return manifest
}

type deskReference struct {
	Delivery string          `json:"delivery_id"`
	ID       string          `json:"reference_id"`
	More     []deskReference `json:"more,omitempty"`
}

func (d ReferenceSupportDesk) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	var ref deskReference
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &ref) != nil || ref.ID == "" {
		return d.HistorySupportDesk.VerifyCallback(ctx, req)
	}
	if !supportDeskAdapter.Signature.Verify(req, req.GetSettings()[supportDeskAdapter.SecretSetting], time.Time{}) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	references := []*v1.NotificationReference{{Kind: "ticket-closed", Id: ref.ID, DeliveryId: ref.Delivery}}
	for _, more := range ref.More {
		references = append(references, &v1.NotificationReference{Kind: "ticket-closed", Id: more.ID, DeliveryId: more.Delivery})
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: references,
		}},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusNoContent},
	}, nil
}

// SupportDeskReference supplies a signed callback containing only a ticket notification.
func SupportDeskReference(secret, deliveryID, referenceID string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(deskReference{Delivery: deliveryID, ID: referenceID})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

// SupportDeskReferences supplies one signed callback naming several tickets, each by its delivery id
// and reference id.
func SupportDeskReferences(secret string, first [2]string, more ...[2]string) *v1.VerifyCallbackRequest {
	batch := deskReference{Delivery: first[0], ID: first[1]}
	for _, pair := range more {
		batch.More = append(batch.More, deskReference{Delivery: pair[0], ID: pair[1]})
	}
	body, _ := json.Marshal(batch)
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
	if ref.GetId() == "throttled" || (d.ReadThrottled != nil && d.ReadThrottled()) {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}}, nil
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
