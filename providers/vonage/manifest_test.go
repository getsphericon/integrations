package vonage_test

import (
	"encoding/json"
	"testing"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/vonage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifestDescribesAccountAndSenderSettings(t *testing.T) {
	manifest := vonage.New(nil, "").Manifest
	for name, test := range map[string]struct {
		schema string
		// secret tells of each field whether it is written and never shown.
		secret map[string]bool
	}{
		"account": {manifest.GetAccountSchemaJson(), map[string]bool{"apiKey": true, "apiSecret": true, "signatureSecret": true}},
		"sender":  {manifest.GetUseSchemasJson()[integrationv1.Capability_CAPABILITY_SMS_SEND.String()], map[string]bool{"from": false}},
	} {
		t.Run(name, func(t *testing.T) {
			var schema struct {
				Properties map[string]struct {
					WriteOnly bool `json:"writeOnly"`
				} `json:"properties"`
			}
			require.NoError(t, json.Unmarshal([]byte(test.schema), &schema))
			secret := map[string]bool{}
			for key, field := range schema.Properties {
				secret[key] = field.WriteOnly
			}
			assert.Equal(t, test.secret, secret)
		})
	}
}

func TestManifestShowsASenderByItsFromField(t *testing.T) {
	raw := vonage.New(nil, "").Manifest.GetUseSchemasJson()[integrationv1.Capability_CAPABILITY_SMS_SEND.String()]
	var schema struct {
		Identity []string `json:"x-identity"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	assert.Equal(t, []string{"from"}, schema.Identity)
}
