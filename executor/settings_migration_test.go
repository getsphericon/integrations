package executor_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

type settingsV2 struct{}

func (p settingsV2) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), Settings: p}
}

func (settingsV2) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "fixture", DisplayName: "Fixture", SettingsVersion: 2,
		DataSource:           &v1.DataSourceDefinition{},
		SettingsVersionsRead: []uint32{1, 2},
	}
}

func (settingsV2) MigrateSettings(_ context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	if req.GetSettings()["key"] == "" {
		return &v1.MigrateSettingsResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	return &v1.MigrateSettingsResponse{Settings: map[string]string{"apiKey": req.GetSettings()["key"]}}, nil
}

func TestSettingsMigrationInBothExecutors(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(settingsV2{}.provider()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			request := &v1.MigrateSettingsRequest{ProviderId: "fixture", SettingsVersion: 1, ToVersion: 2, Settings: map[string]string{"key": "example"}}
			result, err := executor.MigrateSettings(t.Context(), request)
			if err != nil || result.GetIssue().GetKind() != 0 || result.GetSettings()["apiKey"] != "example" {
				t.Fatal("expected translated settings")
			}
			request.Settings = nil
			result, err = executor.MigrateSettings(t.Context(), request)
			if err != nil || result.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(result.GetSettings()) != 0 {
				t.Fatal("expected a request for new authorization")
			}
			request.SettingsVersion = 3
			result, err = executor.MigrateSettings(t.Context(), request)
			if err != nil || result.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatal("expected an unsupported downgrade")
			}
		})
	}
}
