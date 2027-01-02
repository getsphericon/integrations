package segmentformat_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
	"google.golang.org/protobuf/proto"
)

func TestBatchExecutorContract(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(segment.New()); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(rudderstack.New()); err != nil {
		t.Fatal(err)
	}
	identify := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: "identify", UserId: "u",
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
	}
	bad := &v1.EventSourceResult{
		Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
			Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_MESSAGE_NOT_OBJECT, Reason: "the message is not a JSON object",
		}},
	}
	track := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: "track", UserId: "u",
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Finished", PropertiesJson: []byte(`{"id":9007199254740993}`)}},
	}
	for name, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		for _, provider := range []string{segment.ID, rudderstack.ID} {
			t.Run(name+"/"+provider, func(t *testing.T) {
				normalize := func(body string) *v1.NormalizeEventSourceResponse {
					t.Helper()
					res, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
						ProviderId: provider, SettingsVersion: 1, Body: []byte(body),
					})
					if err != nil {
						t.Fatal(err)
					}
					return res
				}
				items := []json.RawMessage{
					json.RawMessage(`{"type":"identify","messageId":"identify","userId":"u"}`), json.RawMessage(`null`),
					json.RawMessage(`{"type":"track","messageId":"track","userId":"u","event":"Finished","properties":{"id":9007199254740993}}`),
				}
				entry := items[0]
				// A batch is an object's "batch" array or, as Segment posts it, the array alone.
				for shape, wrap := range map[string]func([]json.RawMessage) string{
					"batch": func(items []json.RawMessage) string { return jsontest.Of(map[string]any{"batch": items}) },
					"array": func(items []json.RawMessage) string { return " \n" + jsontest.Of(items) },
				} {
					t.Run(shape, func(t *testing.T) {
						got := normalize(wrap(items))
						want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{identify, bad, track}}
						if !proto.Equal(want, got) {
							t.Fatalf("normalized batch differs from expectation: %v", got)
						}
						atLimit := normalize(wrap(slices.Repeat([]json.RawMessage{entry}, 100)))
						if !proto.Equal(&v1.NormalizeEventSourceResponse{Results: slices.Repeat([]*v1.EventSourceResult{identify}, 100)}, atLimit) {
							t.Fatal("100 items should all normalize")
						}
						for name, refused := range map[string]struct {
							items  []json.RawMessage
							reason string
							code   v1.EventSourceRefusalCode
							limit  uint32
						}{
							"over the limit": {slices.Repeat([]json.RawMessage{entry}, 101), "batch exceeds the limit of 100 messages", v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BATCH_TOO_LARGE, 100},
							"empty":          {[]json.RawMessage{}, "batch must be a nonempty array of messages", v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_BATCH, 0},
						} {
							got := normalize(wrap(refused.items))
							want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{{
								Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
									Reason: refused.reason, InvalidBody: true, Code: refused.code, Limit: refused.limit,
								}},
							}}}
							if !proto.Equal(want, got) {
								t.Fatalf("%s: batch should yield one envelope refusal: %v", name, got)
							}
						}
					})
				}

			})
		}
	}
}
