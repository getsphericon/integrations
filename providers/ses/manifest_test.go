package ses_test

import (
	"encoding/json"
	"slices"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/ses"
)

func TestManifestListsItsInboundAdapters(t *testing.T) {
	var names []string
	for _, adapter := range ses.New(nil).Manifest().GetInboundAdapters() {
		if adapter.GetSigningScheme() == "" || adapter.GetSecretSchemaJson() == "" {
			t.Fatalf("incomplete inbound adapter: %v", adapter)
		}
		names = append(names, adapter.GetName())
	}
	if len(names) != 2 || names[0] != "sns" || names[1] != "eventPublishing" {
		t.Fatalf("unexpected inbound adapters: %v", names)
	}
}

func TestManifestShowsASenderByItsFromAddress(t *testing.T) {
	raw := ses.New(nil).Manifest().GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()]
	var schema struct {
		Required   []string                   `json:"required"`
		Identity   []string                   `json:"x-identity"`
		Checked    []string                   `json:"x-checked"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(schema.Identity, []string{"from"}) || !slices.Equal(schema.Required, []string{"from"}) {
		t.Fatalf("the email use schema is %s", raw)
	}
	if !slices.Equal(schema.Checked, []string{"configurationSet"}) {
		t.Fatalf("the email use schema names no setting the account check reads: %s", raw)
	}
	if _, ok := schema.Properties["configurationSet"]; !ok {
		t.Fatalf("the email use schema has no configuration set: %s", raw)
	}
}

func TestManifestReadsMailFrom(t *testing.T) {
	if !ses.New(nil).Manifest().GetReadsMailFrom() {
		t.Fatal("SES keeps the envelope of a Sending domain, and its manifest says so")
	}
}

func TestManifestNamesTheMailFromPermissionAndEchoesOrigin(t *testing.T) {
	manifest := ses.New(nil).Manifest()
	if manifest.GetMailFromPermission() != "ses:GetEmailIdentity" {
		t.Fatalf("the permission to read MAIL FROM is %q", manifest.GetMailFromPermission())
	}
	for _, adapter := range manifest.GetInboundAdapters() {
		headers := adapter.GetOriginHeaders()
		if len(headers) != 1 || headers[0].GetName() != "X-SES-MESSAGE-TAGS" || headers[0].GetValue() != "sphericon-origin={origin}" {
			t.Fatalf("adapter %s echoes origin as %v", adapter.GetName(), headers)
		}
	}
}
