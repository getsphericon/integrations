package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestSupportDeskSignedCallback(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(integrationstest.SupportDesk{}); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			verifier := executor.(integrations.CallbackExecutor)
			req := integrationstest.SupportDeskClosure("desk-secret", "close-42", "person-7", "42")
			req.Settings = map[string]string{"secret": "different-secret"}
			result, err := verifier.VerifyCallback(t.Context(), req)
			if err != nil || result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC {
				t.Fatalf("invalid signature: %v, %v", result, err)
			}
			req.Settings["secret"] = "desk-secret"
			result, err = verifier.VerifyCallback(t.Context(), req)
			batch := result.GetBusinessEvents()
			ops := batch.GetOperations()
			if err != nil || batch.GetDeliveryId() != "close-42" || len(ops) != 1 ||
				ops[0].GetTrack().GetAction() != "Ticket Closed" || ops[0].GetUserId() != "person-7" ||
				string(ops[0].GetTrack().GetPropertiesJson()) != `{"ticket":"42"}` || result.GetAcknowledgement().GetStatusCode() != 204 {
				t.Fatalf("signed callback: %v, %v", result, err)
			}
			result, err = verifier.VerifyCallback(t.Context(), integrationstest.SupportDeskBatch("desk-secret", "batch-42", "person-7", "42"))
			ops = result.GetBusinessEvents().GetOperations()
			if err != nil || len(ops) != 7 || ops[0].GetIdentify() == nil || ops[0].GetUserId() != "person-7" ||
				ops[1].GetTrack().GetAction() != "Ticket Closed" || ops[1].GetUserId() != "" ||
				ops[2].GetIgnore() == nil || ops[3].GetRefusal() == nil || ops[4].GetTrack().GetAction() != "Order Completed" ||
				ops[5].GetTrack().GetAction() != "Ticket Reopened" || ops[6].GetOrder() == nil {
				t.Fatalf("ordered mixed callback: %v, %v", result, err)
			}
			challenge := integrationstest.SupportDeskChallenge("desk-secret", "prove-address")
			result, err = verifier.VerifyCallback(t.Context(), challenge)
			if err != nil || result.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED ||
				string(result.GetChallenge().GetBody()) != "prove-address" || len(result.GetBusinessEvents().GetOperations()) != 0 {
				t.Fatalf("challenge: %v, %v", result, err)
			}
		})
	}
}
