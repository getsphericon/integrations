package segment_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/segment"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(segment.New()))
	t.Run("embedded", func(t *testing.T) { run(t, registry) })
	t.Run("grpc", func(t *testing.T) { run(t, integrationstest.Remote(t, registry)) })
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	require.NoError(t, err)
	return body
}

// normalized is the one result of a delivery.
func normalized(t *testing.T, executor integrations.Executor, body []byte) *v1.EventSourceResult {
	t.Helper()
	reply, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
		ProviderId: segment.ID, SettingsVersion: 1, Body: body,
	})
	require.NoError(t, err)
	assert.Nil(t, reply.GetIssue())
	require.Len(t, reply.GetResults(), 1)
	return reply.GetResults()[0]
}

// same compares two results, and their properties and traits as JSON.
func same(t *testing.T, want, got *v1.EventSourceResult) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform(),
		protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json"), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json")))
	if track := want.GetTrack(); track != nil {
		jsontest.Same(t, got.GetTrack().GetPropertiesJson(), string(track.GetPropertiesJson()))
	}
	if identify := want.GetIdentify(); identify != nil {
		jsontest.Same(t, got.GetIdentify().GetTraitsJson(), string(identify.GetTraitsJson()))
	}
}

func TestSegmentExecutorPreservesRecordedOperations(t *testing.T) {
	at := func(value string) *timestamppb.Timestamp {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		require.NoError(t, err)
		return timestamppb.New(parsed)
	}
	for name, want := range map[string]*v1.EventSourceResult{
		"track_server": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			MessageId: "node-5a3e9c21-8d17-4c6b-b0a4-91e3f7d2c5aa", OccurredAt: at("2026-12-11T11:30:00Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Subscription Renewed", PropertiesJson: []byte(`{"plan":"pro","seats":3}`),
			}},
		},
		"page": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			MessageId: "ajs-next-page-6f1c2d90", AnonymousId: "9f2b7c0e-3b1a-4c55-8f7e-0a6d1c2e4b11",
			OccurredAt: at("2026-12-11T11:10:00.123Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "page.view", PropertiesJson: []byte(`{"path":"/pricing","referrer":"https://www.google.com/","title":"Pricing","url":"https://stark.example.com/pricing?plan=pro"}`),
			}},
		},
		"screen": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1", MessageId: "ios-screen-0b8d4e17",
			OccurredAt: at("2026-12-11T11:15:00Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "screen.view", PropertiesJson: []byte(`{"name":"Course Library"}`),
			}},
		},
		"identify_traits_whole": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-whole-segment",
			MessageId: "segment-identify-traits-whole", Email: "stale@example.com", Phone: "+14155550199",
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{
				TraitsJson: []byte(`{"firstName":"Top"}`),
			}},
		},
		"group": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_GROUP, UserId: "user-1", OccurredAt: at("2026-12-11T11:20:00Z"),
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{
				Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_GROUP_CALL, Reason: "a group call is not recorded",
			}},
		},
		"alias": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_ALIAS, UserId: "user-1", OccurredAt: at("2026-12-11T11:25:00Z"),
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{
				Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_ALIAS_CALL, Reason: "an alias call is not recorded",
			}},
		},
		"precision": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, AnonymousId: "9007199254740993", MessageId: "9007199254740997",
			OccurredAt: at("2026-12-11T11:30:00.123456789Z"),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Imported", PropertiesJson: []byte(`{"nested":{"total":123456789.123456789},"sequence":9007199254740995}`),
			}},
		},
		"fallback": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, UserId: "user-1", MessageId: "fallback", Email: "example@example.com",
			OccurredAt: at("2026-12-11T11:30:00Z"),
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{
				TraitsJson: []byte(`{"email":"example@example.com","sequence":9007199254740993}`),
			}},
		},
		"missing_id": {
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: "user-1",
			Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
				Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID,
				Reason: "messageId is required: supply a stable ID and reuse it on retries",
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor) {
				same(t, want, normalized(t, executor, fixture(t, name)))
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
		assert.Equal(t, "segment", manifest.GetProviderId())
		assert.Equal(t, "Segment", manifest.GetDisplayName())
		assert.EqualValues(t, 1, manifest.GetSettingsVersion())
		assert.NotEmpty(t, manifest.GetIconUrl())
		assert.NotEmpty(t, manifest.GetSetupInstructions())
		assert.Equal(t, v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED, manifest.GetDataSource().GetReceiveEvents().GetMode())
		sections := manifest.GetSetupSections()
		require.Len(t, sections, 2)
		assert.NotEmpty(t, sections[0].GetTitle())
		assert.NotEmpty(t, sections[0].GetBody())
		assert.Equal(t, "Verify delivery", sections[1].GetTitle())
		assert.NotEmpty(t, sections[1].GetBody())
	})
}

func TestAnUnknownSettingsVersionIsUnsupported(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor) {
		reply, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
			ProviderId: segment.ID, SettingsVersion: 2, Body: fixture(t, "track_server"),
		})
		require.NoError(t, err)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, reply.GetIssue().GetKind())
		assert.Empty(t, reply.GetResults())
	})
}

// malformed is cut short, and no reason or error repeats what it holds.
const malformed = `{"private-field":`

func TestMalformedInputIsAPermanentRefusal(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor) {
		same(t, &v1.EventSourceResult{Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
			Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BODY_NOT_JSON, Reason: "the body is not valid JSON", InvalidBody: true,
		}}}, normalized(t, executor, []byte(malformed)))
	})
}

func TestATransportFailureIsAnErrorWithoutItsCause(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///offline",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("private proxy address")
		}))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	reply, err := executor.NewRemote(conn).NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
		ProviderId: segment.ID, SettingsVersion: 1, Body: []byte(malformed),
	})
	assert.Nil(t, reply)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, "executor RPC failed", status.Convert(err).Message())
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := segment.New().EventSource.NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}

// Every delivery yields a bounded sequence of operations or refusals.
func FuzzSegmentExecutorNormalization(f *testing.F) {
	files, err := filepath.Glob("testdata/*.json")
	require.NoError(f, err)
	require.NotEmpty(f, files)
	for _, file := range files {
		body, err := os.ReadFile(file)
		require.NoError(f, err)
		f.Add(body)
	}
	f.Add([]byte(""))
	f.Add([]byte("null"))
	f.Add([]byte(`[{"type":"identify","messageId":"m","userId":"u"},null]`))
	f.Add([]byte(`{"type":"track","userId":"u","timestamp":"not a time"}`))

	registry := executor.NewRegistry()
	require.NoError(f, registry.Register(segment.New()))
	f.Fuzz(func(t *testing.T, body []byte) {
		reply, err := registry.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
			ProviderId: segment.ID, SettingsVersion: 1, Body: body,
		})
		require.NoError(t, err)
		results := reply.GetResults()
		assert.NotEmpty(t, results)
		assert.LessOrEqual(t, len(results), integrations.MaxEventSourceOperations)
		for _, item := range results {
			assert.NotNil(t, item.GetOperation())
			if refusal := item.GetRefusal(); refusal != nil {
				assert.NotEqual(t, v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNSPECIFIED, refusal.GetCode())
			} else {
				assert.NotEmpty(t, item.GetUserId()+item.GetAnonymousId(), "an operation names someone")
			}
			if ignored := item.GetIgnore(); ignored != nil {
				assert.NotEqual(t, v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_UNSPECIFIED, ignored.GetCode())
			}
		}
	})
}
