package meta_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/meta"
)

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"104000000000001","status":"CONNECTED"}`)
	}))
	t.Cleanup(fixture.Close)
	registry := executor.NewRegistry()
	if err := registry.Register(meta.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, meta.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: meta.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, UseSettings: example.Sender,
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetFeatures()) != 1 ||
				report.GetFeatures()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
