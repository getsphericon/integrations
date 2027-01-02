package telegram_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/stretchr/testify/assert"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	s := &service{routes: map[string]reply{call(token, "getMe"): bot(123, "fixture_bot")}}
	integrationstest.SettingsVersions(t, registry(t, s), telegram.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			s.calls = nil
			saved := account(example.Account)
			saved.SettingsVersion = version
			report := check(t, executor, &v1.CheckConnectionRequest{Account: saved})
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, []string{call(example.Account["token"], "getMe")}, s.calls)
		})
}
