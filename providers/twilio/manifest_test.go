package twilio_test

import (
	"encoding/json"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifestShowsASenderByItsFromField(t *testing.T) {
	raw := twilio.New(nil, "").Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_SMS_SEND.String()]
	var schema struct {
		Identity []string `json:"x-identity"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	assert.Equal(t, []string{"from"}, schema.Identity)
}
