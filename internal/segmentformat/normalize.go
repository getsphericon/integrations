// Package segmentformat normalizes the message format shared by Segment and RudderStack.
package segmentformat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func Normalize(body []byte) []*v1.EventSourceResult {
	if !json.Valid(body) {
		return invalidEnvelope(&v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BODY_NOT_JSON, Reason: "the body is not valid JSON"})
	}
	// Segment's webhook destination posts a batch as a bare array of messages:
	// https://github.com/segmentio/action-destinations/blob/55b8b1dc075ca741e3de2da49eb5195a1e9b88de/packages/destination-actions/src/destinations/webhook/send/index.ts
	batch := json.RawMessage(body)
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		raw := object(body)
		if raw == nil {
			return invalidEnvelope(&v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNEXPECTED_BODY, Reason: "the body is not a JSON object or array"})
		}
		var hasBatch bool
		if batch, hasBatch = raw["batch"]; !hasBatch && messageType(raw) != "batch" {
			return []*v1.EventSourceResult{normalizeMessage(raw, true)}
		}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(batch, &items); err != nil || len(items) == 0 {
		return invalidEnvelope(&v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_BATCH, Reason: "batch must be a nonempty array of messages"})
	}
	if len(items) > integrations.MaxEventSourceOperations {
		return invalidEnvelope(&v1.EventSourceRefusal{
			Code:   v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BATCH_TOO_LARGE,
			Reason: fmt.Sprintf("batch exceeds the limit of %d messages", integrations.MaxEventSourceOperations),
			Limit:  integrations.MaxEventSourceOperations,
		})
	}
	results := make([]*v1.EventSourceResult, 0, len(items))
	for _, item := range items {
		results = append(results, normalizeMessage(object(item), false))
	}
	return results
}

func invalidEnvelope(refusal *v1.EventSourceRefusal) []*v1.EventSourceResult {
	refusal.InvalidBody = true
	return []*v1.EventSourceResult{refuse(&v1.EventSourceResult{}, refusal)}
}

func messageType(raw map[string]json.RawMessage) string {
	return strings.ToLower(strings.TrimSpace(text(raw["type"])))
}

func normalizeMessage(raw map[string]json.RawMessage, single bool) *v1.EventSourceResult {
	result := &v1.EventSourceResult{}
	if raw == nil {
		return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_MESSAGE_NOT_OBJECT, Reason: "the message is not a JSON object"})
	}
	if _, nested := raw["batch"]; nested || messageType(raw) == "batch" {
		return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NESTED_BATCH, Reason: "nested batches are not accepted"})
	}
	call := messageType(raw)
	switch call {
	case "":
		return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_TYPE, Reason: "the message has no type", InvalidBody: single})
	case "track", "page", "screen":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK
	case "identify":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY
	case "group":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_GROUP
	case "alias":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_ALIAS
	}
	result.MessageId = strings.TrimSpace(text(raw["messageId"]))
	result.UserId = strings.TrimSpace(text(raw["userId"]))
	result.AnonymousId = strings.TrimSpace(text(raw["anonymousId"]))
	if result.UserId == "" && result.AnonymousId == "" {
		return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_IDENTITY, Reason: "the message names no one: it needs a userId or an anonymousId", InvalidBody: single})
	}

	var at time.Time
	for _, name := range []string{"timestamp", "originalTimestamp"} {
		input := text(raw[name])
		if input == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, input)
		if err != nil || timestamppb.New(parsed).CheckValid() != nil {
			return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME, Reason: name + " is not an RFC 3339 time", Field: name, InvalidBody: single})
		}
		if at.IsZero() {
			at = parsed
		}
	}
	if !at.IsZero() {
		result.OccurredAt = timestamppb.New(at)
	}
	switch result.Call {
	case v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY:
		if result.MessageId == "" {
			return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID, Reason: "messageId is required: supply a stable ID and reuse it on retries"})
		}
	}

	context := contextTraits(raw)
	result.Email = text(context["email"])
	result.Phone = text(context["phone"])
	switch call {
	case "track", "page", "screen":
		track := trackOf(call, raw)
		if track.Action == "" {
			return refuse(result, &v1.EventSourceRefusal{Code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_EVENT_NAME, Reason: "a track needs the name of its event"})
		}
		result.Operation = &v1.EventSourceResult_Track{Track: track}
	case "identify":
		traits := object(raw["traits"])
		if len(traits) == 0 {
			traits = context
		}
		result.Operation = &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: jsonObject(traits)}}
	case "group":
		ignore(result, v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_GROUP_CALL, "a group call is not recorded")
	case "alias":
		ignore(result, v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_ALIAS_CALL, "an alias call is not recorded")
	default:
		ignore(result, v1.EventSourceIgnoreCode_EVENT_SOURCE_IGNORE_CODE_OTHER_CALL, "the call type is not recorded")
	}
	return result
}

func trackOf(call string, raw map[string]json.RawMessage) *v1.EventSourceTrack {
	properties := object(raw["properties"])
	action := text(raw["event"])
	switch call {
	case "page":
		action = "page.view"
		input := properties
		properties = map[string]json.RawMessage{}
		for _, key := range []string{"url", "path", "title", "referrer"} {
			if value, ok := input[key]; ok {
				properties[key] = value
			}
		}
	case "screen":
		action = "screen.view"
		name := raw["name"]
		if text(name) == "" {
			name = properties["name"]
			var value string
			if json.Unmarshal(name, &value) != nil || value == "" {
				name = nil
			}
		} else {
			// A screen name read from the top-level field is always recorded as text.
			name, _ = json.Marshal(text(name))
		}
		properties = map[string]json.RawMessage{}
		if name != nil {
			properties["name"] = name
		}
	}
	return &v1.EventSourceTrack{Action: action, PropertiesJson: jsonObject(properties)}
}

func contextTraits(raw map[string]json.RawMessage) map[string]json.RawMessage {
	return object(object(raw["context"])["traits"])
}

func object(raw []byte) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func jsonObject(raw map[string]json.RawMessage) []byte {
	if raw == nil {
		return nil
	}
	// Every value was decoded from a valid JSON object.
	data, _ := json.Marshal(raw)
	return data
}

func text(raw json.RawMessage) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return ""
	}
	switch value := value.(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	}
	return ""
}

func refuse(result *v1.EventSourceResult, refusal *v1.EventSourceRefusal) *v1.EventSourceResult {
	result.Operation = &v1.EventSourceResult_Refusal{Refusal: refusal}
	return result
}

func ignore(result *v1.EventSourceResult, code v1.EventSourceIgnoreCode, reason string) {
	result.Operation = &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Code: code, Reason: reason}}
}
