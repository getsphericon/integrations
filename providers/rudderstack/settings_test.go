package rudderstack_test

import (
	"os"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/rudderstack"
)

// A source saved in each settings version the adapter reads normalizes a delivery.
func TestSavedSettingsVersions(t *testing.T) {
	body, err := os.ReadFile("testdata/track_server.json")
	if err != nil {
		t.Fatal(err)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(rudderstack.New()); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, "rudderstack",
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			reply, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
				ProviderId: "rudderstack", SettingsVersion: version, Body: body,
			})
			if err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || len(reply.GetResults()) != 1 {
				t.Fatalf("normalization returned %v, %v", reply, err)
			}
		})
}
