package rudderstack_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A source saved in each settings version the adapter reads normalizes a delivery.
func TestSavedSettingsVersions(t *testing.T) {
	body := fixture(t, "track_server")
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(rudderstack.New()))
	integrationstest.SettingsVersions(t, registry, rudderstack.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			assert.Empty(t, example.Account, "a delivery is normalized without any setting")
			reply, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
				ProviderId: rudderstack.ID, SettingsVersion: version, Body: body,
			})
			require.NoError(t, err)
			assert.Nil(t, reply.GetIssue())
			require.Len(t, reply.GetResults(), 1)
			assert.Equal(t, "Invoice Paid", reply.GetResults()[0].GetTrack().GetAction())
		})
}
