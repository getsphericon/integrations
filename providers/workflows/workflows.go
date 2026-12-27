// Package workflows describes HTTP API clients that need only a setup guide.
package workflows

import (
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Providers lists the built-in guides for registration alongside executable adapters.
func Providers() []integrations.Provider {
	return []integrations.Provider{
		guide("zapier", "Zapier", "Send events from a Zap.", "After the trigger, add a Webhooks by Zapier action. Choose POST, set the payload type to JSON and map the trigger fields to the example body."),
		guide("n8n", "n8n", "Send events from an n8n workflow.", "Add an HTTP Request node after the trigger. Choose POST, enable Send Body, select JSON and map values from the previous node."),
		guide("make", "Make", "Send events from a Make scenario.", "After the trigger, add the HTTP module and select Make a request. Choose POST and set the body content type to application/json. Map values from the previous module."),
	}
}

func guide(id, name, description, instructions string) integrations.Provider {
	return integrations.Provider{Manifest: &v1.ProviderManifest{
		ProviderId: id, DisplayName: name, Description: description,
		SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, Maturity: v1.Maturity_MATURITY_STABLE,
		DocumentationUrl: "https://getsphericon.com/docs/guide/api",
		DataSource:       &v1.DataSourceDefinition{},
		SetupSections: []*v1.SetupSection{
			{Title: "Configure the HTTP action", Body: instructions},
			{Title: "Check the request", Body: "Use the API URL and headers in the example. Store the token in a private credential. Run the workflow with a test contact and check the HTTP response before turning it on."},
		},
	}}
}
