package rudderstack_test

import (
	"os"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestRudderStackExecutorPreservesRecordedOperations(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(rudderstack.New()); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		file string
		want *v1.EventSourceResult
	}{
		{"track_server", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			MessageId:  "go-3c8e1a5d-7f24-4b90-a6d3-1e5c9b7f2a48",
			OccurredAt: timestamppb.New(time.Date(2026, 12, 11, 11, 40, 1, 102000000, time.UTC)),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Invoice Paid", PropertiesJson: []byte(`{"amount":4200,"currency":"EUR"}`),
			}},
		}},
		{"group", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_GROUP, UserId: "user-1",
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{
				Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_GROUP_CALL, Reason: "a group call is not recorded",
			}},
		}},
		{"missing_id", &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-1",
			Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
				Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID,
				Reason: "messageId is required: supply a stable ID and reuse it on retries",
			}},
		}},
	}

	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(name, func(t *testing.T) {
			manifests, err := executor.ListProviders(t.Context())
			if err != nil || len(manifests) != 1 {
				t.Fatalf("expected one provider manifest, got %d, %v", len(manifests), err)
			}
			manifest := manifests[0]
			if manifest.GetProviderId() != "rudderstack" || manifest.GetDisplayName() != "RudderStack" ||
				manifest.GetSettingsVersion() != 1 || manifest.GetIconUrl() == "" || manifest.GetSetupInstructions() == "" ||
				manifest.GetDocumentationUrl() != "https://getsphericon.com/docs/integrations/rudderstack/" ||
				manifest.GetDataSource().GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED {
				t.Fatal("expected RudderStack's Event source manifest")
			}
			sections := manifest.GetSetupSections()
			if len(sections) != 2 || sections[0].GetTitle() == "" || sections[0].GetBody() == "" ||
				sections[1].GetTitle() != "Verify delivery" || sections[1].GetBody() == "" {
				t.Fatalf("missing setup or verification guide: %v", sections)
			}
			for _, test := range tests {
				t.Run(test.file, func(t *testing.T) {
					body, err := os.ReadFile("testdata/" + test.file + ".json")
					if err != nil {
						t.Fatal(err)
					}
					res, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
						ProviderId: "rudderstack", SettingsVersion: 1, Body: body,
					})
					want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{test.want}}
					if err != nil || !proto.Equal(want, res) {
						t.Fatalf("normalized fixture differs from expectation: got %v, error %v", res, err)
					}
				})
			}
		})
	}
}
