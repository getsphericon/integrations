package workflows_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/workflows"
)

func TestWorkflowGuides(t *testing.T) {
	registry := integrations.NewRegistry()
	for _, p := range workflows.Providers() {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(name, func(t *testing.T) {
			guides, err := executor.ListProviders(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			steps := map[string]string{"zapier": "Webhooks by Zapier", "n8n": "HTTP Request", "make": "Make a request"}
			if len(guides) != len(steps) {
				t.Fatalf("got %d guides", len(guides))
			}
			for _, guide := range guides {
				action, ok := steps[guide.GetProviderId()]
				if !ok || !slices.Equal(guide.GetCapabilities(), []v1.Capability{v1.Capability_CAPABILITY_HTTP_API_GUIDE}) || guide.GetOauth() != nil || guide.GetAccountSchemaJson() != "" {
					t.Fatalf("expected a guide without account setup for %q", guide.GetProviderId())
				}
				sections := guide.GetSetupSections()
				if len(sections) == 0 || !strings.Contains(sections[0].GetBody(), action) {
					t.Errorf("missing HTTP action %q for %s", action, guide.GetDisplayName())
				}
			}
		})
	}
}
