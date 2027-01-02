package integrationstest_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/samber/lo"
)

func TestSupportDeskTopicSubscription(t *testing.T) {
	provider := &integrationstest.ManagedSupportDesk{}
	registry := executor.NewRegistry()
	if err := registry.Register(provider.Provider()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			req := &v1.TopicSubscriptionRequest{
				Account: &v1.Account{
					ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-42",
					Access: integrations.ByCredentials(map[string]string{"apiKey": "desk-key"}),
				},
				TopicId: "ticket-opened", Url: "https://example.com/callback", Active: true,
				Parameters:           map[string]string{"queue": "general"},
				VerificationSettings: map[string]string{"secret": "desk-secret"},
			}
			res, err := executor.SetTopicSubscription(t.Context(), req)
			if err != nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("unknown topic: %v, %v", res, err)
			}
			req.TopicId = "ticket-closed"
			res, err = executor.SetTopicSubscription(t.Context(), req)
			if err != nil || res == nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("register topic: %v, %v", res, err)
			}
			// The sets asked for since the last success make this the largest of the requests that keep the common bound.
			req.PreviousParameters = sets(100)
			res, err = executor.SetTopicSubscription(t.Context(), req)
			if err != nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("many earlier parameters: %v, %v", res, err)
			}
			req.PreviousParameters = sets(300)
			res, err = executor.SetTopicSubscription(t.Context(), req)
			if !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Fatalf("past the bound: %v, %v", res, err)
			}
			req.PreviousParameters = nil
			req.Active = false
			res, err = executor.SetTopicSubscription(t.Context(), req)
			if err != nil || res == nil || res.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("remove topic: %v, %v", res, err)
			}
		})
	}
}

// sets are parameters of about a kilobyte each.
func sets(count int) []*v1.TopicParameters {
	return lo.Times(count, func(int) *v1.TopicParameters {
		return &v1.TopicParameters{Values: map[string]string{"queue": strings.Repeat("q", 1000)}}
	})
}
