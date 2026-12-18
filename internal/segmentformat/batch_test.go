package segmentformat_test

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/rudderstack"
	"github.com/getsphericon/integrations/providers/segment"
)

func TestBatchExecutorContract(t *testing.T) {
	registry := integrations.NewRegistry()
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
		Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{Reason: "the message is not a JSON object"}},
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
					res, err := executor.(integrations.EventSourceNormalizer).NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
						ProviderId: provider, SettingsVersion: 1, Body: []byte(body),
					})
					if err != nil {
						t.Fatal(err)
					}
					return res
				}
				got := normalize(`{"batch":[{"type":"identify","messageId":"identify","userId":"u"},null,{"type":"track","messageId":"track","userId":"u","event":"Finished","properties":{"id":9007199254740993}}]}`)
				want := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{identify, bad, track}}
				if !proto.Equal(want, got) {
					t.Fatalf("normalized batch differs from expectation: %v", got)
				}
				entry := `{"type":"identify","messageId":"identify","userId":"u"}`
				atLimit := normalize(`{"batch":[` + strings.Repeat(entry+",", 99) + entry + `]}`)
				wantAtLimit := &v1.NormalizeEventSourceResponse{}
				for range 100 {
					wantAtLimit.Results = append(wantAtLimit.Results, identify)
				}
				if !proto.Equal(wantAtLimit, atLimit) {
					t.Fatal("100 items should all normalize")
				}
				overLimit := normalize(`{"batch":[` + strings.Repeat(entry+",", 100) + entry + `]}`)
				wantRefused := &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{{
					Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{
						Reason: "batch exceeds the limit of 100 messages", InvalidBody: true,
					}},
				}}}
				if !proto.Equal(wantRefused, overLimit) {
					t.Fatalf("oversized batch should yield one envelope refusal: %v", overLimit)
				}

			})
		}
	}
}
