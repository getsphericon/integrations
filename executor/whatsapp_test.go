package executor_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestSendWhatsAppRefusesAnUnsupportedProvider(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(vonage.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.SendWhatsApp(t.Context(), &integrationv1.SendWhatsAppRequest{
				Account: &integrationv1.Account{ProviderId: "vonage", SettingsVersion: 1, Access: integrations.ByCredentials(nil)}, To: "+12025550101",
				Template: &integrationv1.WhatsAppTemplate{
					Name: "hello", Language: "en",
				},
			})
			if err != nil || response.GetResult().GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetResult().GetDiagnostic() != integrationv1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER ||
				response.GetResult().GetFailureKind() != integrationv1.FailureKind_FAILURE_KIND_UNSUPPORTED {
				t.Fatalf("want an unsupported refusal, got %v, %v", response, err)
			}
		})
	}
}
