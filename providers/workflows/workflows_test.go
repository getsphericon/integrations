package workflows_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/workflows"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowGuides(t *testing.T) {
	registry := executor.NewRegistry()
	for _, provider := range workflows.Providers() {
		require.NoError(t, registry.Register(provider))
	}
	steps := map[string]string{"zapier": "Webhooks by Zapier", "n8n": "HTTP Request", "make": "Make a request"}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			listed, err := executor.ListProviders(t.Context())
			require.NoError(t, err)
			assert.Len(t, listed, len(steps))
			guides := map[string]*v1.ProviderManifest{}
			for _, guide := range listed {
				guides[guide.GetProviderId()] = guide
			}
			for id, action := range steps {
				t.Run(id, func(t *testing.T) {
					require.Contains(t, guides, id)
					guide := guides[id]
					assert.NotNil(t, guide.GetDataSource())
					// A guide needs no account.
					assert.Nil(t, guide.GetOauth())
					assert.Empty(t, guide.GetAccountSchemaJson())
					require.NotEmpty(t, guide.GetSetupSections())
					assert.Contains(t, guide.GetSetupSections()[0].GetBody(), action)
				})
			}
		})
	}
}
