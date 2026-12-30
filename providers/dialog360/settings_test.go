package dialog360_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/dialog360"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := newRegistry(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"health_status":{"can_send_message":"AVAILABLE"},"display_phone_number":"+1 202-555-0100","id":"106540352242922"}`)
	})
	integrationstest.SettingsVersions(t, registry, dialog360.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: dialog360.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
