package rudderstack_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(rudderstack.New()))
	t.Run("embedded", func(t *testing.T) { run(t, registry) })
	t.Run("grpc", func(t *testing.T) { run(t, integrationstest.Remote(t, registry)) })
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	require.NoError(t, err)
	return body
}

func TestRudderStackExecutorPreservesRecordedOperations(t *testing.T) {
	for name, want := range map[string]*v1.EventSourceResult{
		"track_server": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			MessageId:  "go-3c8e1a5d-7f24-4b90-a6d3-1e5c9b7f2a48",
			OccurredAt: timestamppb.New(time.Date(2026, 12, 11, 11, 40, 1, 102000000, time.UTC)),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Invoice Paid", PropertiesJson: []byte(`{"amount":4200,"currency":"EUR"}`),
			}},
		},
		"group": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_GROUP, UserId: "user-1",
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{
				Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_GROUP_CALL, Reason: "a group call is not recorded",
			}},
		},
		"missing_id": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-1",
			Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
				Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID,
				Reason: "messageId is required: supply a stable ID and reuse it on retries",
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor) {
				reply, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
					ProviderId: rudderstack.ID, SettingsVersion: 1, Body: fixture(t, name),
				})
				require.NoError(t, err)
				assert.Nil(t, reply.GetIssue())
				require.Len(t, reply.GetResults(), 1)
				got := reply.GetResults()[0]
				assert.Empty(t, cmp.Diff(want, got, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
				if track := want.GetTrack(); track != nil {
					jsontest.Same(t, got.GetTrack().GetPropertiesJson(), string(track.GetPropertiesJson()))
				}
			})
		})
	}
}

func TestTheManifestGuidesTheSetup(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor) {
		manifests, err := executor.ListProviders(t.Context())
		require.NoError(t, err)
		require.Len(t, manifests, 1)
		manifest := manifests[0]
		assert.Equal(t, "rudderstack", manifest.GetProviderId())
		assert.Equal(t, "RudderStack", manifest.GetDisplayName())
		assert.EqualValues(t, 1, manifest.GetSettingsVersion())
		assert.NotEmpty(t, manifest.GetIconUrl())
		assert.NotEmpty(t, manifest.GetSetupInstructions())
		assert.Equal(t, "https://getsphericon.com/docs/integrations/rudderstack/", manifest.GetDocumentationUrl())
		assert.Equal(t, v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED, manifest.GetDataSource().GetReceiveEvents().GetMode())
		sections := manifest.GetSetupSections()
		require.Len(t, sections, 2)
		assert.NotEmpty(t, sections[0].GetTitle())
		assert.NotEmpty(t, sections[0].GetBody())
		assert.Equal(t, "Verify delivery", sections[1].GetTitle())
		assert.NotEmpty(t, sections[1].GetBody())
	})
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := rudderstack.New().EventSource.NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}
