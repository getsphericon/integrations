package integrationstest

import (
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/segment"
)

// EventFeed is a separate Event source identity that accepts Segment's webhook format.
type EventFeed struct{ segment.Provider }

func (EventFeed) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "fixture-event-feed", DisplayName: "Example Event Feed", SettingsVersion: 1,
		Capabilities:     []v1.Capability{v1.Capability_CAPABILITY_EVENT_SOURCE},
		DocumentationUrl: "https://example.com/event-feed",
		SetupSections:    []*v1.SetupSection{{Title: "Forward events", Body: "Use the connection's Key."}},
	}
}
