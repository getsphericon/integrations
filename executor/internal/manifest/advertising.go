package manifest

import (
	"errors"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func validateAdAudiences(manifest *v1.ProviderManifest) error {
	if manifest.GetAdAudiences() != nil && manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "" {
		return errors.New("ad audiences require an account that can be checked")
	}
	return nil
}

func validateAdSpend(manifest *v1.ProviderManifest) error {
	spend := manifest.GetAdSpend()
	switch {
	case spend == nil:
		return nil
	case manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "":
		return errors.New("ad spend requires an account that can be checked")
	case strings.TrimSpace(spend.GetPermission()) == "":
		return errors.New("ad spend names no permission that reads it")
	}
	return nil
}
