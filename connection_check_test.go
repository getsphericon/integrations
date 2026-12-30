package integrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// timedCheck keeps how long its last check may last.
type timedCheck struct{ left time.Duration }

func (c *timedCheck) CheckConnection(ctx context.Context, _ *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	at, _ := ctx.Deadline()
	c.left = time.Until(at)
	return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE}, nil
}

func (*timedCheck) LoadWarehouseTable(context.Context, *v1.WarehouseTableTarget, integrations.WarehouseRemovalList, integrations.WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	return &v1.LoadWarehouseTableResponse{}, nil
}

func (*timedCheck) SwapWarehouseTable(context.Context, *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	return &v1.SwapWarehouseTableResponse{}, nil
}

// A database that runs each statement as a job of seconds cannot try what a feed does as fast as one looks at an account.
func TestTheCheckForAFeedHasMoreTime(t *testing.T) {
	check := &timedCheck{}
	registry := integrations.NewRegistry()
	manifest := &v1.ProviderManifest{
		ProviderId: "example-database", DisplayName: "Example", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED}, AccountSchemaJson: `{}`,
	}
	if err := registry.Register(integrations.Provider{Manifest: manifest, Connection: check, WarehouseFeed: check}); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		for feed, most := range map[string]time.Duration{"": 5 * time.Second, "example-feed": 25 * time.Second} {
			_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{ProviderId: "example-database", SettingsVersion: 1, WarehouseFeed: feed})
			if err != nil || check.left > most || check.left < most-2*time.Second {
				t.Errorf("%s, feed %q: the check has %v, want %v: %v", name, feed, check.left, most, err)
			}
		}
	}
}
