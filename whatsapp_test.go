package integrations_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestSendWhatsAppRefusesAnUnsupportedProvider(t *testing.T) {
	registry := integrations.NewRegistry()
	if err := registry.Register(vonage.New(nil, "")); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			response, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(t.Context(), &integrationv1.SendWhatsAppRequest{
				ProviderId: "vonage", SettingsVersion: 1, To: "+12025550101",
				Template: &integrationv1.WhatsAppTemplate{
					Name: "hello", Language: "en", Category: integrationv1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY,
				},
			})
			if err != nil || response.GetOutcome() != integrationv1.SendOutcome_SEND_OUTCOME_REFUSED ||
				response.GetDiagnostic() != integrationv1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER ||
				response.GetFailureKind() != integrationv1.FailureKind_FAILURE_KIND_UNSUPPORTED {
				t.Fatalf("want an unsupported refusal, got %v, %v", response, err)
			}
		})
	}
}
