package integrationstest

import (
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/segment"
)

// EventFeed is a separate Event source identity that accepts Segment's webhook format.
func EventFeed() integrations.Provider {
	provider := segment.New()
	provider.Manifest = &v1.ProviderManifest{
		ProviderId: "fixture-event-feed", DisplayName: "Example Event Feed", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED},
		},
		DocumentationUrl: "https://example.com/event-feed",
		SetupSections:    []*v1.SetupSection{{Title: "Forward events", Body: "Use the connection's Key."}},
	}
	return provider
}
