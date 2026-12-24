package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestManagedSupportDeskCoversTheContract(t *testing.T) {
	provider := &integrationstest.ManagedSupportDesk{}
	registry := integrations.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			credentials := map[string]string{"apiKey": "desk-key"}
			check, err := executor.(integrations.ConnectionChecker).CheckConnection(ctx, &v1.CheckConnectionRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, Credentials: credentials, AccountId: "desk-43",
			})
			if err != nil || check.GetAccountId() != "desk-43" {
				t.Fatalf("bound account: %v, %v", check, err)
			}

			subscribed, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, AccountId: "desk-42",
				Credentials: credentials, TopicId: "ticket-closed", Url: "https://example.com/callback", Active: true,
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
			verified, err := executor.(integrations.CallbackExecutor).VerifyCallback(ctx, callback)
			references := verified.GetBusinessEvents().GetNotificationReferences()
			if err != nil || len(references) != 1 || len(references[0].GetFacts()) == 0 || references[0].GetPerson().GetEmail() != "person@example.com" {
				t.Fatalf("reference: %v, %v", verified, err)
			}
			resolved, err := executor.(integrations.NotificationResolver).ResolveNotification(ctx, &v1.ResolveNotificationRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, AccountId: "desk-42",
				Credentials: credentials, Reference: references[0],
			})
			if items := resolved.GetOperations().GetItems(); err != nil || len(items) != 1 || items[0].GetEmail() != "person@example.com" {
				t.Fatalf("resolved: %v, %v", resolved, err)
			}

			page, err := executor.(integrations.ImportStreamReader).ReadImportPage(ctx, &v1.ReadImportPageRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1, AccountId: "desk-42",
				Credentials: credentials, StreamId: "orders", SyncMode: "backfill",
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
