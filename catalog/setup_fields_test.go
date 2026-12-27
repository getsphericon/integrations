package catalog_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/getsphericon/integrations/catalog"
)

type setupSchema struct {
	Schema     string `json:"$schema"`
	Required   []string
	Properties map[string]struct {
		Description string
		Default     string
		Enum        []string
		OneOf       []struct{ Const, Title string }
		Examples    []string
		Labels      map[string]string `json:"x-labels"`
	}
}

const draft202012 = "https://json-schema.org/draft/2020-12/schema"

// compileSetupSchema fails the test unless a JSON Schema 2020-12 validator accepts the schema, so a
// caller can compile it with any standard implementation.
func compileSetupSchema(t *testing.T, raw string) {
	t.Helper()
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("setup.json", document); err != nil {
		t.Fatal(err)
	}
	if _, err := compiler.Compile("setup.json"); err != nil {
		t.Errorf("the schema does not compile as JSON Schema 2020-12: %v", err)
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
	manifests := bundled(t, catalog.Options{})
	private := bundled(t, catalog.Options{ProviderOptions: `{"smtp":{"allowPrivateHosts":true},"postgres":{"allowPrivateHosts":true}}`})
	manifests["private smtp"], manifests["private postgres"] = private["smtp"], private["postgres"]
	for name, manifest := range manifests {
		t.Run(name, func(t *testing.T) {
			if manifest.GetDocumentationUrl() == "" {
				t.Error("the manifest links to no setup guide")
			}
			raws := slices.Collect(maps.Values(manifest.GetUseSchemasJson()))
			// A service that only calls us, or that a guide alone connects, has no account to fill in.
			if account := manifest.GetAccountSchemaJson(); account != "" {
				raws = append(raws, account)
				for field, definition := range readSetupSchema(t, account).Properties {
					if definition.Description == "" {
						t.Errorf("account field %s has no description", field)
					}
				}
			}
			for _, raw := range raws {
				schema := readSetupSchema(t, raw)
				if schema.Schema != draft202012 {
					t.Errorf("the schema declares %q, not JSON Schema 2020-12", schema.Schema)
				}
				compileSetupSchema(t, raw)
				for field, definition := range schema.Properties {
					if len(definition.Enum) != 0 {
						t.Errorf("%s: a closed list names its values with oneOf, not enum", field)
					}
					choices := slices.Clone(definition.Examples)
					for _, choice := range definition.OneOf {
						if choice.Const == "" || choice.Title == "" {
							t.Errorf("%s: choice %q has no const or title", field, choice.Const)
						}
						choices = append(choices, choice.Const)
					}
					for _, example := range definition.Examples {
						if definition.Labels[example] == "" {
							t.Errorf("%s: example %q has no label", field, example)
						}
					}
					if len(definition.Labels) != len(definition.Examples) {
						t.Errorf("%s: labels name values that are not examples", field)
					}
					if definition.Default != "" && len(choices) != 0 && !slices.Contains(choices, definition.Default) {
						t.Errorf("%s: default %q is not offered", field, definition.Default)
					}
				}
			}
		})
	}
}
