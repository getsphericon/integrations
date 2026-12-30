package manifest

import (
	"errors"
	"slices"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// validateSettingsVersions checks that the version written is one of those read.
func validateSettingsVersions(manifest *v1.ProviderManifest) error {
	read := slices.Sorted(slices.Values(manifest.GetSettingsVersionsRead()))
	if manifest.GetSettingsVersion() == 0 || !integrations.ReadsSettings(manifest, manifest.GetSettingsVersion()) ||
		read[0] == 0 || len(slices.Compact(read)) != len(manifest.GetSettingsVersionsRead()) {
		return errors.New("settings versions must be distinct, positive and include the version written")
	}
	return nil
}
