package catalog_test

import (
	"slices"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	"github.com/getsphericon/integrations/examples/examplecdp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
)

// eventSourceBodies are deliveries that reach every refusal and ignored call of each
// EventSourceNormalizer, by provider. A new adapter adds its own.
func eventSourceBodies() map[string][]string {
	over := slices.Repeat([]any{map[string]any{}}, integrations.MaxEventSourceOperations+1)
	segmentFormat := []string{
		`{`, `7`, `[]`, jsontest.Of(over), `[7]`, `[{"batch":[]}]`, `{}`, `{"type":"track"}`,
		`{"type":"track","userId":"u","timestamp":"yesterday"}`,
		`{"type":"identify","userId":"u"}`,
		`{"type":"track","userId":"u","messageId":"m"}`,
		`{"type":"group","userId":"u"}`, `{"type":"alias","userId":"u"}`, `{"type":"poll","userId":"u"}`,
	}
	return map[string][]string{
		segment.ID:     segmentFormat,
		rudderstack.ID: segmentFormat,
		examplecdp.ID: {
			`{`, `[]`, `{"records":[]}`, jsontest.Of(map[string]any{"records": over}), `{"records":[7]}`,
			`{}`, `{"operation":"merge"}`, `{"operation":"track"}`, `{"at":"yesterday"}`, `{"id":7}`,
		},
	}
}

func TestEventSourceNormalizersSayWhyWithACode(t *testing.T) {
	registry, err := catalog.New(catalog.Options{}, examplecdp.New())
	if err != nil {
		t.Fatal(err)
	}
	manifests, err := registry.ListProviders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bodies := eventSourceBodies()
	for _, manifest := range manifests {
		// The registry holds a provider to an EventSourceNormalizer exactly when it declares this mode.
		if manifest.GetDataSource().GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED {
			continue
		}
		id := manifest.GetProviderId()
		t.Run(id, func(t *testing.T) {
			deliveries := bodies[id]
			if len(deliveries) == 0 {
				t.Fatal("add the deliveries this adapter refuses or ignores to eventSourceBodies")
			}
			for _, body := range deliveries {
				res, err := registry.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
					ProviderId: id, SettingsVersion: manifest.GetSettingsVersion(), Body: []byte(body),
				})
				if err != nil || len(res.GetResults()) == 0 {
					t.Fatalf("%.80q: %v, %v", body, res.GetIssue(), err)
				}
				for _, result := range res.GetResults() {
					if refusal := result.GetRefusal(); refusal != nil && refusal.GetCode() == v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNSPECIFIED {
						t.Errorf("%.80q: the refusal %q has no code", body, refusal.GetReason())
					}
					if ignored := result.GetIgnore(); ignored != nil && ignored.GetCode() == v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_UNSPECIFIED {
						t.Errorf("%.80q: the ignored call %q has no code", body, ignored.GetReason())
					}
				}
			}
		})
	}
}
