package integrations

import (
	"context"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// SettingsMigrator translates one stored account or use without provider side effects.
// An implementation must never create credentials, change account identity or log settings.
type SettingsMigrator interface {
	MigrateSettings(context.Context, *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error)
}

const settingsMigrationTimeout = 3 * time.Second

func (r *Registry) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, settingsMigrationTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validMigration(req) {
		return unsupportedMigration(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	migrator, ok := entry.provider.(SettingsMigrator)
	if !ok || req.GetToVersion() != entry.manifest.GetSettingsVersion() ||
		!slices.Contains(entry.manifest.GetSettingsMigrationFrom(), req.GetFromVersion()) ||
		(req.GetCapability() != v1.Capability_CAPABILITY_UNSPECIFIED &&
			!slices.Contains(entry.manifest.GetCapabilities(), req.GetCapability())) {
		return unsupportedMigration(), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "MigrateSettings", req, migrator.MigrateSettings)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil || proto.Size(result) > 32<<10 {
		return nil, errExecutorOperation
	}
	if result.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.MigrateSettingsResponse{Issue: result.GetIssue()}, nil
	}
	return result, nil
}

func (r *remote) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, settingsMigrationTimeout)
	defer cancel()
	if !validMigration(req) {
		return unsupportedMigration(), nil
	}
	result, err := r.client.MigrateSettings(ctx, req)
	if status.Code(err) == codes.Unimplemented {
		return unsupportedMigration(), nil
	}
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) MigrateSettings(ctx context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	migrator, ok := s.executor.(SettingsMigrator)
	if !ok {
		return unsupportedMigration(), nil
	}
	result, err := migrator.MigrateSettings(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}

func validMigration(req *v1.MigrateSettingsRequest) bool {
	if req.GetProviderId() == "" || req.GetFromVersion() == 0 || req.GetToVersion() == 0 ||
		req.GetFromVersion() == req.GetToVersion() || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedMigration() *v1.MigrateSettingsResponse {
	return &v1.MigrateSettingsResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
