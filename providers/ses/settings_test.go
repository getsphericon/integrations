package ses_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account saved in each settings version the adapter reads passes its check, made with its region and key.
func TestSavedSettingsVersions(t *testing.T) {
	s := serve(t, answer(http.StatusOK, "", workingAccount))
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(ses.New(s.client())))
	integrationstest.SettingsVersions(t, registry, ses.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			before := len(s.calls())
			report := check(t, executor, &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: ses.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			calls := s.calls()[before:]
			require.Len(t, calls, 1)
			assert.Equal(t, "GET email.eu-west-1.amazonaws.com/v2/email/account", calls[0].name)
			assert.Contains(t, calls[0].header.Get("Authorization"), "Credential=fixture/")
		})
}
