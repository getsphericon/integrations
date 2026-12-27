package integrationstest_test

import (
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestSupportDeskNotificationReference(t *testing.T) {
	occurred := time.Date(2026, time.January, 5, 10, 0, 0, 0, time.UTC)
	readAt := occurred.Add(time.Hour)
	registry := integrations.NewRegistry()
	if err := registry.Register(integrationstest.ReferenceSupportDesk{OccurredAt: occurred, ReadAt: readAt}); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			callback := integrationstest.SupportDeskReference("desk-secret", "delivery-42", "stored")
			verifier := executor.(integrations.CallbackExecutor)
			callback.Settings["secret"] = "wrong-secret"
			reply, err := verifier.VerifyCallback(t.Context(), callback)
			if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Fatalf("tampered reference: %v, %v", reply, err)
			}
			callback.Settings["secret"] = "desk-secret"
			reply, err = verifier.VerifyCallback(t.Context(), callback)
			batch := reply.GetBusinessEvents()
			if err != nil || reply.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
				reply.GetAcknowledgement().GetStatusCode() != 204 || len(batch.GetNotificationReferences()) != 1 ||
				batch.GetNotificationReferences()[0].GetDeliveryId() != "delivery-42" ||
				batch.GetNotificationReferences()[0].GetId() != "stored" || len(batch.GetOperations()) != 0 {
				t.Fatalf("verified reference: %v, %v", reply, err)
			}
			resolver := executor.(integrations.NotificationResolver)
			read := &v1.ResolveNotificationRequest{
				ProviderId: integrationstest.SupportDeskProviderID, SettingsVersion: 1,
				AccountId: "desk-42", Credentials: map[string]string{"apiKey": "desk-key"}, Reference: batch.GetNotificationReferences()[0],
			}
			for _, id := range []string{"stored", "current", "missing", "closed", "outage", "throttled"} {
				read.Reference.Id = id
				resolution, err := resolver.ResolveNotification(t.Context(), read)
				switch id {
				case "missing":
					if err != nil || resolution.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND {
						t.Fatalf("missing occurrence: %v, %v", resolution, err)
					}
				case "closed":
					if err != nil || resolution.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
						t.Fatalf("inaccessible occurrence: %v, %v", resolution, err)
					}
				case "throttled":
					if err != nil || resolution.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || resolution.GetResult() != nil {
						t.Fatalf("throttled read: %v, %v", resolution, err)
					}
				case "outage":
					if err == nil || resolution != nil {
						t.Fatalf("temporary outage: %v, %v", resolution, err)
					}
				default:
					operations := resolution.GetOperations().GetItems()
					if err != nil || len(operations) != 2 || operations[0].GetIdentify() == nil ||
						operations[1].GetTrack().GetAction() != "Ticket Closed" ||
						!operations[1].GetOccurredAt().AsTime().Equal(occurred) {
						t.Fatalf("ordered occurrence facts: %v, %v", resolution, err)
					}
					asOf := operations[1].GetPropertiesAsOf()
					if (id == "stored" && asOf != nil) || (id == "current" && !asOf.AsTime().Equal(readAt)) {
						t.Fatalf("%s properties as of: %v", id, asOf)
					}
				}
			}
		})
	}
}

func TestSupportDeskNamesSeveralTicketsInOneCallback(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(integrationstest.ReferenceSupportDesk{}); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			callback := integrationstest.SupportDeskReferences("desk-secret", [2]string{"delivery-1", "stored"}, [2]string{"delivery-2", "missing"})
			reply, err := executor.(integrations.CallbackExecutor).VerifyCallback(t.Context(), callback)
			references := reply.GetBusinessEvents().GetNotificationReferences()
			if err != nil || len(references) != 2 || references[0].GetDeliveryId() != "delivery-1" || references[1].GetDeliveryId() != "delivery-2" || references[1].GetId() != "missing" {
				t.Fatalf("references = %v, %v", references, err)
			}
		})
	}
}
