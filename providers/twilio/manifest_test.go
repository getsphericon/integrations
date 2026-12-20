package twilio_test

import (
	"encoding/json"
	"slices"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/twilio"
)

func TestManifestShowsASenderByItsFromField(t *testing.T) {
	raw := twilio.New(nil, "").Manifest().GetUseSchemasJson()[v1.Capability_CAPABILITY_SMS_SEND.String()]
	var schema struct {
		Identity []string `json:"x-identity"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(schema.Identity, []string{"from"}) {
		t.Fatalf("the SMS use schema names no sender identity: %s", raw)
	}
}
