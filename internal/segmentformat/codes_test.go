package segmentformat_test

import (
	"strings"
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

// executors answers for both adapters of the format, embedded and over gRPC.
func executors(t *testing.T) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	for _, provider := range []integrations.Provider{segment.New(), rudderstack.New()} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)}
}

// answer checks what each adapter and executor make of a body that holds one message.
func answer(t *testing.T, body string, check func(*testing.T, *v1.EventSourceResult)) {
	t.Helper()
	for mode, executor := range executors(t) {
		for _, provider := range []string{segment.ID, rudderstack.ID} {
			t.Run(mode+"/"+provider, func(t *testing.T) {
				res, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
					ProviderId: provider, SettingsVersion: 1, Body: []byte(body),
				})
				if err != nil || len(res.GetResults()) != 1 {
					t.Fatalf("expected one result: %v, %v", res, err)
				}
				check(t, res.GetResults()[0])
			})
		}
	}
}

func TestRefusalsCarryACode(t *testing.T) {
	overLimit := "[" + strings.Repeat("{},", integrations.MaxEventSourceOperations) + "{}]"
	for name, test := range map[string]struct {
		body string
		want *v1.EventSourceRefusal
	}{
		"not JSON": {`{"type":`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BODY_NOT_JSON,
			Reason: "the body is not valid JSON", InvalidBody: true,
		}},
		"not an object or array": {`7`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNEXPECTED_BODY,
			Reason: "the body is not a JSON object or array", InvalidBody: true,
		}},
		"empty batch": {`{"batch":[]}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_BATCH,
			Reason: "batch must be a nonempty array of messages", InvalidBody: true,
		}},
		"batch over the limit": {overLimit, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BATCH_TOO_LARGE,
			Reason: "batch exceeds the limit of 100 messages", InvalidBody: true, Limit: 100,
		}},
		"message not an object": {`[7]`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_MESSAGE_NOT_OBJECT,
			Reason: "the message is not a JSON object",
		}},
		"nested batch": {`[{"batch":[]}]`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NESTED_BATCH,
			Reason: "nested batches are not accepted",
		}},
		"no type": {`{}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_TYPE,
			Reason: "the message has no type", InvalidBody: true,
		}},
		"no one": {`{"type":"track"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_IDENTITY,
			Reason: "the message names no one: it needs a userId or an anonymousId", InvalidBody: true,
		}},
		"unreadable timestamp": {`{"type":"track","messageId":"m","userId":"u","timestamp":"yesterday"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME,
			Reason: "timestamp is not an RFC 3339 time", InvalidBody: true, Field: "timestamp",
		}},
		"unreadable originalTimestamp": {`{"type":"track","messageId":"m","userId":"u","originalTimestamp":"yesterday"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME,
			Reason: "originalTimestamp is not an RFC 3339 time", InvalidBody: true, Field: "originalTimestamp",
		}},
		"unreadable timestamp and no messageId": {`{"type":"track","userId":"u","timestamp":"yesterday"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME,
			Reason: "timestamp is not an RFC 3339 time", InvalidBody: true, Field: "timestamp",
		}},
		"no messageId": {`{"type":"identify","userId":"u"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID,
			Reason: "messageId is required: supply a stable ID and reuse it on retries",
		}},
		"track without an event": {`{"type":"track","messageId":"m","userId":"u"}`, &v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_EVENT_NAME,
			Reason: "a track needs the name of its event",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			answer(t, test.body, func(t *testing.T, got *v1.EventSourceResult) {
				if !proto.Equal(test.want, got.GetRefusal()) {
					t.Fatalf("expected the refusal %v, got %v", test.want, got)
				}
			})
		})
	}
}

func TestIgnoredCallsCarryACode(t *testing.T) {
	for call, want := range map[string]*v1.EventSourceIgnore{
		"group": {Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_GROUP_CALL, Reason: "a group call is not recorded"},
		"alias": {Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_ALIAS_CALL, Reason: "an alias call is not recorded"},
		"poll":  {Code: v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_OTHER_CALL, Reason: "the call type is not recorded"},
	} {
		t.Run(call, func(t *testing.T) {
			answer(t, jsontest.Of(map[string]string{"type": call, "userId": "u"}), func(t *testing.T, got *v1.EventSourceResult) {
				if !proto.Equal(want, got.GetIgnore()) {
					t.Fatalf("expected the ignored call %v, got %v", want, got)
				}
			})
		})
	}
}
