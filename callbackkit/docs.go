package callbackkit

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"text/template"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var docsPage = template.Must(template.New("receive-only setup").Funcs(template.FuncMap{
	"join": strings.Join,
}).Parse(`<!-- Generated from the adapter manifest by go generate. DO NOT EDIT. -->

# {{.Manifest.GetDisplayName}}

{{.Manifest.GetDescription}}

## Setup

{{.Manifest.GetSetupInstructions}}
{{range .Manifest.GetSetupSections}}
### {{.GetTitle}}

{{.GetBody}}
{{end}}
## Callback contract

- Provider ID is ` + "`{{.Manifest.GetProviderId}}`" + `
- Settings version is {{.Manifest.GetSettingsVersion}}
- Request headers are {{join .Headers ", "}}
{{if .Schema}}
### Verification settings

` + "```json" + `
{{.Schema}}
` + "```" + `
{{end -}}
`))

// WriteDocs renders the receive-only setup page from an adapter manifest.
func WriteDocs(w io.Writer, manifest *v1.ProviderManifest) error {
	reception := manifest.GetDataSource().GetReceiveEvents()
	var schema bytes.Buffer
	if raw := reception.GetSettingsSchemaJson(); raw != "" {
		if err := json.Indent(&schema, []byte(raw), "", "  "); err != nil {
			return err
		}
	}
	return docsPage.Execute(w, struct {
		Manifest *v1.ProviderManifest
		Headers  []string
		Schema   string
	}{manifest, reception.GetRequestHeaders(), schema.String()})
}
