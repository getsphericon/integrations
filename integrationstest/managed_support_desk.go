package integrationstest

import (
	"context"
	"errors"
	"sync"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// ManagedSupportDesk adds an authorized account and a subscription API to the signed ticket callbacks.
type ManagedSupportDesk struct {
	SupportDesk
	mu            sync.Mutex
	subscriptions map[string]*v1.TopicSubscriptionRequest
	failNext      bool
}

func (*ManagedSupportDesk) Manifest() *v1.ProviderManifest {
	manifest := (SupportDesk{}).Manifest()
	manifest.AccountSchemaJson = `{"type":"object","additionalProperties":false,"properties":{"apiKey":{"type":"string","title":"API key","minLength":1,"writeOnly":true}},"required":["apiKey"]}`
	manifest.DataSource.SubscriptionTopics = []*v1.SubscriptionTopic{
		{Id: "ticket-closed", DisplayName: "Ticket closed", ParametersSchemaJson: `{"type":"object","additionalProperties":false,"properties":{"queue":{"type":"string","title":"Queue","enum":["general","priority"]}},"required":["queue"]}`},
		{Id: "ticket-resolved", DisplayName: "Ticket resolved"},
		{Id: "ticket-private", DisplayName: "Private ticket"},
	}
	manifest.SetupSections[0].Body = "Enter the signing secret and select the ticket notifications to receive."
	return manifest
}

func (*ManagedSupportDesk) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetCredentials()["apiKey"] != "desk-key" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "desk-42",
		SubscriptionTopics: []*v1.ResourceAccess{{Id: "ticket-private", Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED}},
	}, nil
}

func (m *ManagedSupportDesk) SetTopicSubscription(_ context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetAccountId() != "desk-42" || req.GetCredentials()["apiKey"] != "desk-key" || req.GetTopicId() == "ticket-private" {
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.subscriptions == nil {
		m.subscriptions = make(map[string]*v1.TopicSubscriptionRequest)
	}
	if req.GetActive() {
		m.subscriptions[req.GetTopicId()] = proto.CloneOf(req)
	} else {
		delete(m.subscriptions, req.GetTopicId())
	}
	if m.failNext {
		m.failNext = false
		return nil, errors.New("support desk applied the change but its response was lost")
	}
	return &v1.TopicSubscriptionResponse{}, nil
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
