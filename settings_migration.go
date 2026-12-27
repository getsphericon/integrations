package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// SettingsMigrator translates one stored account or use without provider side effects.
// An implementation must never create credentials, change account identity or log settings.
type SettingsMigrator interface {
	MigrateSettings(context.Context, *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error)
}

const settingsMigrationTimeout = 3 * time.Second

var migrateSettings = operation[SettingsMigrator, *v1.MigrateSettingsRequest, *v1.MigrateSettingsResponse]{
	name: "MigrateSettings", timeout: settingsMigrationTimeout,
	of:     func(p Provider) SettingsMigrator { return p.Settings },
	method: SettingsMigrator.MigrateSettings, rpc: v1.ExecutorV6ServiceClient.MigrateSettings,
	// An adapter that reads one version may still offer it, and has nothing to translate.
	declared: func(manifest *v1.ProviderManifest) bool { return len(manifest.GetSettingsVersionsRead()) > 1 },
	unsaid:   true,
	accepts: func(manifest *v1.ProviderManifest, req *v1.MigrateSettingsRequest) bool {
		return req.GetToVersion() == manifest.GetSettingsVersion() &&
			(req.GetCapability() == v1.Capability_CAPABILITY_UNSPECIFIED || hasCapability(manifest, req.GetCapability()))
	},
	refuse: withIssue(func(issue *v1.Issue) *v1.MigrateSettingsResponse { return &v1.MigrateSettingsResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.MigrateSettingsRequest) bool {
		return req.GetToVersion() != 0 && req.GetToVersion() != req.GetSettingsVersion()
	}),
	// The settings go back in the requests to come.
	sound: func(response *v1.MigrateSettingsResponse) bool { return proto.Size(response) <= maxRequestBytes },
}

func (r *Registry) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	result, err := migrateSettings.run(ctx, r, req)
	if result.GetIssue() != nil {
		// Settings beside an issue are not whole, and nobody is to store them.
		return &v1.MigrateSettingsResponse{Issue: result.GetIssue()}, nil
	}
	return result, err
}

func (r *remote) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	return migrateSettings.call(ctx, r, req)
}

func (s *server) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	return migrateSettings.serve(ctx, s.executor, req)
}
