package dialog360_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/dialog360"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	s, registry := connect(t, reply{body: jsontest.Of(object{
		"health_status": object{"can_send_message": "AVAILABLE"}, "display_phone_number": "+1 202-555-0100", "id": numberID,
	})})
	integrationstest.SettingsVersions(t, registry, dialog360.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			require.NotEmpty(t, example.Account["apiKey"])
			// The fake takes the key of the example alone, and its number is the one that the service shows.
			s.key = example.Account["apiKey"]
			before := len(s.calls())
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: dialog360.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, []string{getHealth}, s.calls()[before:])
		})
}
