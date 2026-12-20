package vonage_test

import (
	"encoding/json"
	"slices"
	"testing"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/vonage"
)

func TestManifestDescribesAccountAndSenderSettings(t *testing.T) {
	manifest := vonage.New(nil, "").Manifest()
	check := func(raw string, want map[string]bool) {
		t.Helper()
		var schema struct {
			Properties map[string]struct{ WriteOnly bool }
		}
		if err := json.Unmarshal([]byte(raw), &schema); err != nil {
			t.Fatal(err)
		}
		if len(schema.Properties) != len(want) {
			t.Fatalf("unexpected properties: %v", schema.Properties)
		}
		for key, secret := range want {
			if field, ok := schema.Properties[key]; !ok || field.WriteOnly != secret {
				t.Errorf("%s: unexpected field: %+v", key, field)
			}
		}
	}
	check(manifest.GetAccountSchemaJson(), map[string]bool{"apiKey": true, "apiSecret": true, "signatureSecret": true})
	check(manifest.GetUseSchemasJson()[integrationv1.Capability_CAPABILITY_SMS_SEND.String()], map[string]bool{"from": false})
}

func TestManifestShowsASenderByItsFromField(t *testing.T) {
	raw := vonage.New(nil, "").Manifest().GetUseSchemasJson()[integrationv1.Capability_CAPABILITY_SMS_SEND.String()]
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
