package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestManagedSupportDeskCoversTheContract(t *testing.T) {
	provider := &integrationstest.ManagedSupportDesk{}
	registry := executor.NewRegistry()
	if err := registry.Register(provider.Provider()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			credentials := map[string]string{"apiKey": "desk-key"}
			check, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-43", Access: integrations.ByCredentials(credentials)},
			})
			if err != nil || check.GetAccountId() != "desk-43" {
				t.Fatalf("bound account: %v, %v", check, err)
			}

			subscribed, err := executor.SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-42", Access: integrations.ByCredentials(credentials)},
				TopicId: "ticket-closed", Url: "https://example.com/callback", Active: true,
				Parameters:         map[string]string{"queue": "general"},
				PreviousParameters: []*v1.TopicParameters{{Values: map[string]string{"queue": "priority"}}},
			})
			secret := subscribed.GetVerificationSettings()["secret"]
			if err != nil || secret == "" {
				t.Fatalf("subscription secret: %v, %v", subscribed, err)
			}
			received := provider.Subscription("ticket-closed")
			if len(received.GetPreviousParameters()) != 1 || received.GetPreviousParameters()[0].GetValues()["queue"] != "priority" {
				t.Fatalf("previous parameters: %v", received)
			}

			callback := integrationstest.SupportDeskEscalation(secret, "escalation-1", "42", "person@example.com")
			verified, err := executor.VerifyCallback(ctx, callback)
			references := verified.GetBusinessEvents().GetNotificationReferences()
			if err != nil || len(references) != 1 || len(references[0].GetFacts()) == 0 || references[0].GetPerson().GetEmail() != "person@example.com" {
				t.Fatalf("reference: %v, %v", verified, err)
			}
			resolved, err := executor.ResolveNotification(ctx, &v1.ResolveNotificationRequest{
				Account:   &v1.Account{ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-42", Access: integrations.ByCredentials(credentials)},
				Reference: references[0],
			})
			if items := resolved.GetOperations().GetItems(); err != nil || len(items) != 1 || items[0].GetEmail() != "person@example.com" {
				t.Fatalf("resolved: %v, %v", resolved, err)
			}

			page, err := executor.ReadImportPage(ctx, &v1.ReadImportPageRequest{
				Account:  &v1.Account{ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Id: "desk-42", Access: integrations.ByCredentials(credentials)},
				StreamId: "orders", SyncMode: "backfill",
			})
			if err != nil || len(page.GetOperations()) != 2 {
				t.Fatalf("orders: %v, %v", page, err)
			}
			order := page.GetOperations()[0].GetEvent().GetOrder()
			if len(order.GetRefunds()) != 1 || order.GetCancelledAt() == "" || page.GetOperations()[1].GetSkipped().GetReason() == 0 {
				t.Fatalf("page: %v", page)
			}
		})
	}
}
