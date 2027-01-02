package meta_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	g, registry := connect(t, fixed(reply{body: jsontest.Of(object{"id": numberID, "status": "CONNECTED"})}))
	integrationstest.SettingsVersions(t, registry, meta.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			require.NotEmpty(t, example.Account["accessToken"])
			require.NotEmpty(t, example.Sender["phoneNumberId"])
			g.token = example.Account["accessToken"]
			before := len(g.calls())
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account:     &v1.Account{ProviderId: meta.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
				UseSettings: example.Sender,
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			require.Len(t, report.GetFeatures(), 1)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetFeatures()[0].GetAvailability())
			// The number and the token of the example are the ones Meta was asked with.
			assert.Equal(t, []string{"GET /v27.0/" + example.Sender["phoneNumberId"]}, g.calls()[before:])
		})
}
