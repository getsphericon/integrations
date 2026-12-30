package manifest

import (
	"errors"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func validateWarehouseFeed(manifest *v1.ProviderManifest) error {
	if HasCapability(manifest, v1.Capability_CAPABILITY_WAREHOUSE_FEED) && manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "" {
		return errors.New("a warehouse feed requires an account that can be checked")
	}
	return nil
}
