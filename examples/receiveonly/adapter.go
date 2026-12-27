// Package receiveonly is a scaffold for a source that receives signed callbacks.
package receiveonly

import (
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/callbackkit"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

//go:generate go run ./internal/gendocs

// New returns a sample adapter. Customize the manifest, signature scheme and
// JSON mapping when adapting it for a provider.
func New() integrations.Provider {
	return callbackkit.Adapter{
		Manifest: &v1.ProviderManifest{
			ProviderId:      "example-receive-only",
			DisplayName:     "Example receive-only source",
			SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
			Description: "Receives signed customer activity from an external service.",
			SetupInstructions: "Register the receiving address in the sending service. " +
				"Enter the same signing secret in both services.",
			SetupSections: []*v1.SetupSection{{
				Title: "Customer activity",
				Body:  "Enable activity notifications and send a sample delivery to verify setup.",
			}},
			DataSource: &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{
				SettingsSchemaJson: `{"type":"object","properties":{"secret":{"type":"string","minLength":1,"title":"Signing secret","writeOnly":true}},"required":["secret"],"additionalProperties":false}`,
			}},
		},
		Signature: webhookhmac.Scheme{
			SignatureHeader: "X-Example-Signature",
			Prefix:          "sha256=",
		},
		SecretSetting: "secret",
		Mapping: callbackkit.Mapping{
			DeliveryID: callbackkit.Field{"id"},
			Records:    callbackkit.Field{"events"},
			Required:   []callbackkit.Field{{"customer", "id"}},
			Operations: []callbackkit.Operation{{
				Result: &v1.EventSourceResult{
					Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK,
					Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
						Action: "Customer Activity",
					}},
				},
				MessageID:  callbackkit.Field{"id"},
				UserID:     callbackkit.Field{"customer", "id"},
				OccurredAt: callbackkit.Field{"occurred_at"},
				Properties: map[string]callbackkit.Field{"category": {"category"}},
			}},
		},
	}.Provider()
}
