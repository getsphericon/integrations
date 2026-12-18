package integrations_test

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/getsphericon/integrations/providers/plivo"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/getsphericon/integrations/providers/shopify"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/getsphericon/integrations/providers/twilio"
	"github.com/getsphericon/integrations/providers/vonage"
)

type setupSchema struct {
	Required   []string
	Properties map[string]struct {
		Description string
		Default     string
		Enum        []string
		Examples    []string
		Labels      map[string]string `json:"x-labels"`
	}
}

func readSetupSchema(t *testing.T, raw string) setupSchema {
	t.Helper()
	var schema setupSchema
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

// A person fills these fields from another service's dashboard, so each says what it is and
// where to find it, and each listed choice has a name.
func TestSetupFieldsExplainThemselves(t *testing.T) {
	for name, manifest := range map[string]*integrationv1.ProviderManifest{
		"meta": meta.New(nil, "").Manifest(), "plivo": plivo.New(nil, "").Manifest(), "ses": ses.New(nil).Manifest(), "shopify": shopify.New(nil).Manifest(),
		"smtp":         smtp.New(smtp.Connection{}, false).Manifest(),
		"private smtp": smtp.New(smtp.Connection{}, true).Manifest(),
		"mailgun":      smtp.NewMailgun(smtp.Connection{}, false).Manifest(),
		"postmark":     smtp.NewPostmark(smtp.Connection{}, false).Manifest(),
		"telegram":     telegram.New(nil, "").Manifest(), "twilio": twilio.New(nil, "").Manifest(), "vonage": vonage.New(nil, "").Manifest(),
	} {
		t.Run(name, func(t *testing.T) {
			if manifest.GetDocumentationUrl() == "" {
				t.Error("the manifest links to no setup guide")
			}
			for field, definition := range readSetupSchema(t, manifest.GetAccountSchemaJson()).Properties {
				if definition.Description == "" {
					t.Errorf("account field %s has no description", field)
				}
			}
			for _, raw := range append(slices.Collect(maps.Values(manifest.GetUseSchemasJson())), manifest.GetAccountSchemaJson()) {
				for field, definition := range readSetupSchema(t, raw).Properties {
					choices := slices.Concat(definition.Enum, definition.Examples)
					for _, choice := range choices {
						if definition.Labels[choice] == "" {
							t.Errorf("%s: choice %q has no label", field, choice)
						}
					}
					if len(definition.Labels) != len(choices) {
						t.Errorf("%s: labels name values that are not offered", field)
					}
					if definition.Default != "" && !slices.Contains(choices, definition.Default) {
						t.Errorf("%s: default %q is not offered", field, definition.Default)
					}
				}
			}
		})
	}
}
