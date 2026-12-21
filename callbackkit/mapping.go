package callbackkit

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Field is a sequence of JSON object keys. An empty path selects nothing.
type Field []string

// Mapping selects a stable delivery ID from the envelope and maps the body or
// an array within it. Fields within operations and variants refer to each record.
type Mapping struct {
	DeliveryID Field
	Records    Field
	// Required lists paths to nonempty strings needed in each record.
	Required   []Field
	Operations []Operation
	Variants   []Variant
}

// Variant replaces the default operations when the raw JSON at Field matches
// Equals. The first matching variant wins.
type Variant struct {
	Field      Field
	Equals     json.RawMessage
	Operations []Operation
}

// Operation maps record fields onto a copy of a fixed normalized operation.
// Track and Identify use the delivery ID when MessageID is omitted.
type Operation struct {
	Result     *v1.EventSourceResult
	MessageID  Field
	UserID     Field
	Email      Field
	OccurredAt Field // RFC3339
	// Properties maps output keys to input fields, retaining each JSON value.
	// It sets Track properties or Identify traits depending on Result.
	Properties map[string]Field
}

type object map[string]json.RawMessage

func (m Mapping) mapBody(body []byte) *v1.BusinessEvents {
	var envelope object
	if json.Unmarshal(body, &envelope) != nil || envelope == nil {
		return nil
	}
	id := m.DeliveryID.text(envelope)
	if id == "" {
		return nil
	}
	records := []object{envelope}
	if len(m.Records) != 0 {
		if json.Unmarshal(m.Records.value(envelope), &records) != nil ||
			len(records) == 0 || len(records) > integrations.MaxEventSourceOperations {
			return nil
		}
	}
	batch := &v1.BusinessEvents{DeliveryId: id}
	for _, record := range records {
		operations := m.selectOperations(record)
		if record == nil || len(operations) == 0 || len(batch.Operations)+len(operations) > integrations.MaxEventSourceOperations {
			return nil
		}
		for _, field := range m.Required {
			if field.text(record) == "" {
				return nil
			}
		}
		for _, operation := range operations {
			result := operation.apply(id, record)
			if result == nil {
				return nil
			}
			batch.Operations = append(batch.Operations, result)
		}
	}
	return batch
}

func (m Mapping) selectOperations(record object) []Operation {
	for _, variant := range m.Variants {
		value := variant.Field.value(record)
		if len(value) != 0 && bytes.Equal(value, variant.Equals) {
			return variant.Operations
		}
	}
	return m.Operations
}

func (op Operation) apply(deliveryID string, record object) *v1.EventSourceResult {
	result := proto.CloneOf(op.Result)
	if result.GetOperation() == nil {
		return nil
	}
	if len(op.UserID) != 0 {
		result.UserId = op.UserID.text(record)
	}
	if len(op.Email) != 0 {
		result.Email = op.Email.text(record)
	}
	if len(op.OccurredAt) != 0 {
		at, err := time.Parse(time.RFC3339Nano, op.OccurredAt.text(record))
		if err != nil {
			return nil
		}
		result.OccurredAt = timestamppb.New(at)
		if !result.OccurredAt.IsValid() {
			return nil
		}
	}
	if result.GetTrack() != nil || result.GetIdentify() != nil {
		result.MessageId = deliveryID
		if len(op.MessageID) != 0 {
			result.MessageId = op.MessageID.text(record)
		}
		if result.MessageId == "" {
			return nil
		}
	}
	if len(op.Properties) != 0 && !op.mapProperties(result, record) {
		return nil
	}
	return result
}

func (op Operation) mapProperties(result *v1.EventSourceResult, record object) bool {
	properties := make(object, len(op.Properties))
	for key, field := range op.Properties {
		if value := field.value(record); value != nil {
			properties[key] = value
		}
	}
	encoded, err := json.Marshal(properties)
	if err != nil {
		return false
	}
	switch operation := result.GetOperation().(type) {
	case *v1.EventSourceResult_Track:
		operation.Track.PropertiesJson = encoded
	case *v1.EventSourceResult_Identify:
		operation.Identify.TraitsJson = encoded
	default:
		return false
	}
	return true
}

func (f Field) value(record object) json.RawMessage {
	var value json.RawMessage
	for i, key := range f {
		value = record[key]
		if i+1 < len(f) {
			record = nil
			if json.Unmarshal(value, &record) != nil {
				return nil
			}
		}
	}
	return value
}

func (f Field) text(record object) string {
	var value string
	if json.Unmarshal(f.value(record), &value) != nil {
		return ""
	}
	return value
}
