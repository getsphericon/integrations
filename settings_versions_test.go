package integrations_test

import (
	"context"
	"slices"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func TestEveryOperationAcceptsEachVersionReadAndNoOther(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	for mode, executor := range operationExecutors(t, adapter) {
		for operation, call := range operationCalls {
			for _, version := range []uint32{1, 2, 3} {
				var want []string
				if version != 3 {
					want = []string{operation}
				}
				response, err := call(t.Context(), executor, version)
				if got := adapter.calls.take(); !slices.Equal(got, want) || err != nil || unsupported(response) != (version == 3) {
					t.Errorf("%s, %s at version %d reached %v and answered %v, %v", mode, operation, version, got, response, err)
				}
			}
		}
	}
}

func TestMigrationGoesFromAVersionReadToTheVersionWritten(t *testing.T) {
	registry := operationExecutors(t, everyOperation{calls: &calls{}})["embedded"].(integrations.SettingsMigrator)
	for _, move := range []struct {
		from, to uint32
		ok       bool
	}{{1, 2, true}, {3, 2, false}, {2, 1, false}} {
		result, err := registry.MigrateSettings(t.Context(), &v1.MigrateSettingsRequest{ProviderId: "direct", FromVersion: move.from, ToVersion: move.to})
		if err != nil || (result.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSPECIFIED) != move.ok {
			t.Errorf("from %d to %d: %v, %v", move.from, move.to, result.GetIssue().GetKind(), err)
		}
	}
}

type declaredVersions struct {
	written uint32
	read    []uint32
}

func (p declaredVersions) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "declared", DisplayName: "Declared", SettingsVersion: p.written, SettingsVersionsRead: p.read,
		DataSource: &v1.DataSourceDefinition{},
	}
}

type declaredMigrator struct{ declaredVersions }

func (declaredMigrator) MigrateSettings(context.Context, *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	return &v1.MigrateSettingsResponse{}, nil
}

func TestRegistrationRefusesSettingsVersionsThatDoNotHoldTogether(t *testing.T) {
	for name, provider := range map[string]integrations.Provider{
		"nothing read":          declaredMigrator{declaredVersions{written: 1}},
		"written one not read":  declaredMigrator{declaredVersions{written: 3, read: []uint32{1, 2}}},
		"version zero read":     declaredMigrator{declaredVersions{written: 1, read: []uint32{0, 1}}},
		"version read twice":    declaredMigrator{declaredVersions{written: 1, read: []uint32{1, 1}}},
		"two without migration": declaredVersions{written: 2, read: []uint32{1, 2}},
	} {
		if err := integrations.NewRegistry().Register(provider); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	for name, provider := range map[string]integrations.Provider{
		"one version":           declaredVersions{written: 1, read: []uint32{1}},
		"the older one written": declaredMigrator{declaredVersions{written: 1, read: []uint32{1, 2}}},
	} {
		if err := integrations.NewRegistry().Register(provider); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
