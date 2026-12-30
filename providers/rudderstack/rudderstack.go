// Package rudderstack normalizes deliveries from RudderStack's webhook destination.
package rudderstack

import (
	"context"
	_ "embed"
	"github.com/getsphericon/integrations"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/segmentformat"
)

//go:embed rudderstack.png
var rudderstackLogo string

const ID = "rudderstack"

type Adapter struct{}

func New() integrations.Provider {
	adapter := Adapter{}
	return integrations.Provider{Manifest: adapter.Manifest(), EventSource: adapter}
}

func (Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId:      ID,
		DisplayName:     "RudderStack",
		SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED},
		},
		Maturity:          v1.Maturity_MATURITY_STABLE,
		Categories:        []*v1.Category{integrations.CategoryCDP()},
		DocumentationUrl:  "https://getsphericon.com/docs/integrations/rudderstack/",
		IconUrl:           "https://cdn.jsdelivr.net/gh/gilbarbara/logos@875d71c5a8e4aa90a33f8b3ea15b8945de9cc183/logos/rudderstack-icon.svg",
		LogoPng:           []byte(rudderstackLogo),
		SetupInstructions: "Forward events from RudderStack using a Webhook destination.",
		SetupSections: []*v1.SetupSection{
			{Title: "Webhook destination", Body: "In RudderStack, add the Webhook destination. Set its method to POST and its URL to the Event source URL. Add an Authorization header with the Event source Key as a Bearer token."},
			{Title: "Verify delivery", Body: "POST a sample payload with the same Authorization header to the test delivery URL. Check the result in Live Events before using the live URL."},
		},
	}
}

func (Adapter) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &v1.NormalizeEventSourceResponse{Results: segmentformat.Normalize(req.GetBody())}, nil
}
