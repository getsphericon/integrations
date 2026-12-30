// Package segment normalizes deliveries from Segment's webhook destination.
package segment

import (
	"context"
	_ "embed"
	"github.com/getsphericon/integrations"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/segmentformat"
)

//go:embed segment.png
var segmentLogo string

const ID = "segment"

type Adapter struct{}

func New() integrations.Provider {
	adapter := Adapter{}
	return integrations.Provider{Manifest: adapter.Manifest(), EventSource: adapter}
}

func (Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId:      ID,
		DisplayName:     "Segment",
		SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED},
		},
		Maturity:          v1.Maturity_MATURITY_STABLE,
		Categories:        []*v1.Category{integrations.CategoryCDP()},
		DocumentationUrl:  "https://getsphericon.com/docs/integrations/segment/",
		IconUrl:           "https://cdn.jsdelivr.net/gh/gilbarbara/logos@875d71c5a8e4aa90a33f8b3ea15b8945de9cc183/logos/segment-icon.svg",
		LogoPng:           []byte(segmentLogo),
		SetupInstructions: "Forward events from Segment using a Webhook (Actions) destination.",
		SetupSections: []*v1.SetupSection{
			{Title: "Webhook (Actions)", Body: "In Segment, create a Webhook (Actions) destination. Set its URL to the Event source URL and send the Key in the Authorization header as a Bearer token. If Enable Batching is on in the mapping, set Batch Size to a number from 1 to 100: a larger batch is refused, and the default is larger."},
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
