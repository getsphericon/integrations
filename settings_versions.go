package integrations

import (
	"errors"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ReadsSettings reports whether the adapter of manifest reads settings of version. Every operation
// that carries settings accepts such a version, and the adapter translates it to its present form.
func ReadsSettings(manifest *v1.ProviderManifest, version uint32) bool {
	return slices.Contains(manifest.GetSettingsVersionsRead(), version)
}

// validateSettingsVersions checks that the version written is one of those read, and that an
// adapter with older or newer versions can translate them.
func validateSettingsVersions(provider Provider, manifest *v1.ProviderManifest) error {
	read := slices.Sorted(slices.Values(manifest.GetSettingsVersionsRead()))
	if manifest.GetSettingsVersion() == 0 || !ReadsSettings(manifest, manifest.GetSettingsVersion()) ||
		read[0] == 0 || len(slices.Compact(read)) != len(manifest.GetSettingsVersionsRead()) {
		return errors.New("settings versions must be distinct, positive and include the version written")
	}
	if _, ok := provider.(SettingsMigrator); !ok && len(read) > 1 {
		return errors.New("missing operation for translating settings between the versions read")
	}
	return nil
}
