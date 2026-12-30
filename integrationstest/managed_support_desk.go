package integrationstest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ManagedSupportDesk adds an authorized account, a subscription API, escalations that are read back
// by reference and a stream of orders to the signed ticket callbacks. Its API key, desk-key, reaches
// the accounts desk-42 and desk-43 and answers for desk-42 unless a check names the other.
type ManagedSupportDesk struct {
	SupportDesk
	mu            sync.Mutex
	subscriptions map[string]*v1.TopicSubscriptionRequest
	secrets       int
	failNext      bool
}

func reachesDesk(account string) bool { return account == "desk-42" || account == "desk-43" }

func (m *ManagedSupportDesk) Provider() integrations.Provider {
	return integrations.Provider{Manifest: m.Manifest(), Callbacks: m, ImportStreams: m, Topics: m, Notifications: m, Connection: m}
}

func (*ManagedSupportDesk) Manifest() *v1.ProviderManifest {
	manifest := (SupportDesk{}).Manifest()
	manifest.AccountSchemaJson = `{"type":"object","additionalProperties":false,"properties":{"apiKey":{"type":"string","title":"API key","minLength":1,"writeOnly":true}},"required":["apiKey"]}`
	manifest.DataSource.SubscriptionTopics = []*v1.SubscriptionTopic{
		{Id: "ticket-closed", DisplayName: "Ticket closed", ParametersSchemaJson: `{"type":"object","additionalProperties":false,"properties":{"queue":{"type":"string","title":"Queue","enum":["general","priority"]}},"required":["queue"]}`},
		{Id: "ticket-resolved", DisplayName: "Ticket resolved"},
		{Id: "ticket-private", DisplayName: "Private ticket"},
	}
	// A subscription makes the signing secret when the member entered none.
	manifest.DataSource.ReceiveEvents.SettingsSchemaJson = `{"type":"object","additionalProperties":false,"properties":{"secret":{"type":"string","title":"Signing secret","minLength":1,"maxLength":256,"writeOnly":true}}}`
	manifest.DataSource.ReceiveEvents.NotificationReferences = true
	manifest.DataSource.ImportStreams = []*v1.ImportStream{
		{Id: "orders", DisplayName: "Support orders", SyncModes: []string{"backfill"}, Reader: v1.ImportReader_IMPORT_READER_ORDERS},
	}
	manifest.SetupSections[0].Body = "Enter the signing secret and select the ticket notifications to receive."
	return manifest
}

func (*ManagedSupportDesk) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetAccount().GetCredentials().GetValues()["apiKey"] != "desk-key" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	account := "desk-42"
	if reachesDesk(req.GetAccount().GetId()) {
		account = req.GetAccount().GetId()
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account,
		SubscriptionTopics: []*v1.ResourceAccess{{Id: "ticket-private", Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}},
	}, nil
}

func (m *ManagedSupportDesk) SetTopicSubscription(_ context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if !reachesDesk(req.GetAccount().GetId()) || req.GetAccount().GetCredentials().GetValues()["apiKey"] != "desk-key" || req.GetTopicId() == "ticket-private" {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.subscriptions == nil {
		m.subscriptions = make(map[string]*v1.TopicSubscriptionRequest)
	}
	response := &v1.TopicSubscriptionResponse{}
	if req.GetActive() {
		stored := proto.CloneOf(req)
		if stored.GetVerificationSettings()["secret"] == "" {
			m.secrets++
			response.VerificationSettings = map[string]string{"secret": fmt.Sprintf("desk-made-secret-%d", m.secrets)}
			stored.VerificationSettings = response.GetVerificationSettings()
		}
		m.subscriptions[req.GetTopicId()] = stored
	} else {
		delete(m.subscriptions, req.GetTopicId())
	}
	if m.failNext {
		m.failNext = false
		return nil, errors.New("support desk applied the change but its response was lost")
	}
	return response, nil
}

// Subscription is the last request that registered the topic, with the secret its webhook signs with,
// or nil when the topic is not registered.
func (m *ManagedSupportDesk) Subscription(topic string) *v1.TopicSubscriptionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.CloneOf(m.subscriptions[topic])
}

// LoseNextSubscriptionResponse models a provider that applies the change before a transport error.
func (m *ManagedSupportDesk) LoseNextSubscriptionResponse() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failNext = true
}

// Registration returns the address and a signed delivery the provider would send to it.
func (m *ManagedSupportDesk) Registration(topic, deliveryID, person, ticket string) (string, *v1.VerifyCallbackRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	req := m.subscriptions[topic]
	if req == nil {
		return "", nil
	}
	return req.GetUrl(), SupportDeskClosure(req.GetVerificationSettings()["secret"], deliveryID, person, ticket)
}

type deskEscalation struct {
	Delivery string `json:"delivery_id,omitempty"`
	Ticket   string `json:"escalated_ticket,omitempty"`
	Priority string `json:"priority"`
	Email    string `json:"email"`
}

// SupportDeskEscalation supplies a signed callback that says what a later read of the ticket cannot
// tell: its priority when it was escalated, and whom it was about.
func SupportDeskEscalation(secret, deliveryID, ticket, email string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(deskEscalation{Delivery: deliveryID, Ticket: ticket, Priority: "high", Email: email})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

func (m *ManagedSupportDesk) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	var escalation deskEscalation
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &escalation) != nil || escalation.Ticket == "" {
		return m.SupportDesk.VerifyCallback(ctx, req)
	}
	if !supportDeskAdapter.Signature.Verify(req, req.GetSettings()[supportDeskAdapter.SecretSetting], time.Time{}) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	facts, err := json.Marshal(deskEscalation{Priority: escalation.Priority, Email: escalation.Email})
	if err != nil {
		return nil, err
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{
				Kind: "ticket-escalated", Id: escalation.Ticket, DeliveryId: escalation.Delivery,
				Facts: facts, Person: &v1.NotificationPerson{Email: escalation.Email},
			}},
		}},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusNoContent},
	}, nil
}

func (m *ManagedSupportDesk) ResolveNotification(_ context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	if !reachesDesk(req.GetAccount().GetId()) || req.GetAccount().GetCredentials().GetValues()["apiKey"] != "desk-key" {
		return ignoredReference(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	}
	ref := req.GetReference()
	var facts deskEscalation
	if ref.GetKind() != "ticket-escalated" || json.Unmarshal(ref.GetFacts(), &facts) != nil {
		return ignoredReference(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	properties, err := json.Marshal(map[string]string{"ticket": ref.GetId(), "priority": facts.Priority})
	if err != nil {
		return nil, err
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: ref.GetDeliveryId(), Email: facts.Email,
		OccurredAt: timestamppb.New(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)),
		Operation:  &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Ticket Escalated", PropertiesJson: properties}},
	}}}}}, nil
}

// ReadImportPage reads the orders stream: one order, refunded in part and then cancelled, and one
// paid in points, which the contract cannot hold.
func (m *ManagedSupportDesk) ReadImportPage(_ context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if !reachesDesk(req.GetAccount().GetId()) || req.GetAccount().GetCredentials().GetValues()["apiKey"] != "desk-key" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
	}
	order := &v1.Order{
		ExternalId: "desk-order-1", OccurredAt: "2026-01-01T10:00:00Z", UpdatedAt: "2026-01-03T10:00:00Z",
		Currency: "USD", Total: "30.00", Email: "customer@example.com",
		Lines:       []*v1.OrderLine{{ProductId: "onboarding", Name: "Onboarding hours", Quantity: "1.5", UnitPrice: "20.00"}},
		Refunds:     []*v1.OrderRefund{{ExternalId: "refund-1", OccurredAt: "2026-01-02T10:00:00Z", Total: "10.00"}},
		CancelledAt: "2026-01-03T10:00:00Z",
	}
	return &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
		{Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}}}},
		{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
			ExternalId: "desk-order-2", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE,
		}}},
	}}, nil
}
