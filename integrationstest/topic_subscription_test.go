package integrationstest_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestSupportDeskTopicSubscription(t *testing.T) {
	provider := &integrationstest.ManagedSupportDesk{}
	registry := integrations.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			subscriber := executor.(integrations.TopicSubscriber)
			req := &v1.TopicSubscriptionRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1,
				AccountId: "desk-42", Credentials: map[string]string{"apiKey": "desk-key"},
				TopicId: "ticket-opened", Url: "https://example.com/callback", Active: true,
				Parameters:           map[string]string{"queue": "general"},
				VerificationSettings: map[string]string{"secret": "desk-secret"},
			}
			res, err := subscriber.SetTopicSubscription(t.Context(), req)
			if err != nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("unknown topic: %v, %v", res, err)
			}
			req.TopicId = "ticket-closed"
			res, err = subscriber.SetTopicSubscription(t.Context(), req)
			if err != nil || res == nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("register topic: %v, %v", res, err)
			}
			// The sets asked for since the last success make this the largest of the requests that keep the common bound.
			req.PreviousParameters = sets(100)
			res, err = subscriber.SetTopicSubscription(t.Context(), req)
			if err != nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("many earlier parameters: %v, %v", res, err)
			}
			req.PreviousParameters = sets(300)
			res, err = subscriber.SetTopicSubscription(t.Context(), req)
			if !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Fatalf("past the bound: %v, %v", res, err)
			}
			req.PreviousParameters = nil
			req.Active = false
			res, err = subscriber.SetTopicSubscription(t.Context(), req)
			if err != nil || res == nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("remove topic: %v, %v", res, err)
			}
		})
	}
}

// sets are parameters of about a kilobyte each.
func sets(count int) []*v1.TopicParameters {
	out := make([]*v1.TopicParameters, count)
	for i := range out {
		out[i] = &v1.TopicParameters{Values: map[string]string{"queue": strings.Repeat("q", 1000)}}
	}
	return out
}
