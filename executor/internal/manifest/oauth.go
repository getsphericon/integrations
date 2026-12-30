package manifest

import (
	"encoding/json"
	"errors"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The account settings of a Provider that authorizes by the account's own keys.
const (
	clientIDSetting     = "clientId"
	clientSecretSetting = "clientSecret"
)

// validateOAuthSetup refuses a grant by keys whose account schema does not say which settings the
// keys are, or that offers what only a member's authorization has.
func validateOAuthSetup(manifest *v1.ProviderManifest) error {
	setup := manifest.GetOauth()
	switch setup.GetGrant() {
	case v1.OAuthGrant_O_AUTH_GRANT_UNSPECIFIED:
		return nil
	case v1.OAuthGrant_O_AUTH_GRANT_CLIENT_CREDENTIALS:
	default:
		return errors.New("invalid OAuth grant")
	}
	if setup.GetSupportsPkce() || setup.GetSupportsIncrementalScopes() || setup.GetUnsignedCallback() {
		return errors.New("a grant by client credentials has no PKCE, no incremental scopes and no callback")
	}
	var schema struct {
		Identity   []string `json:"x-identity"`
		Required   []string `json:"required"`
		Properties map[string]struct {
			WriteOnly bool `json:"writeOnly"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &schema); err != nil {
		return errors.New("a grant by client credentials requires an account schema")
	}
	id, hasID := schema.Properties[clientIDSetting]
	secret, hasSecret := schema.Properties[clientSecretSetting]
	if !hasID || id.WriteOnly || !hasSecret || !secret.WriteOnly || !slices.Equal(schema.Identity, []string{clientIDSetting}) ||
		!slices.Contains(schema.Required, clientIDSetting) || !slices.Contains(schema.Required, clientSecretSetting) {
		return errors.New("a grant by client credentials requires clientId, the identity, and a writeOnly clientSecret")
	}
	return nil
}
