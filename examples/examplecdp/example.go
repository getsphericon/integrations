// Package examplecdp demonstrates an operator-installed Event source adapter.
package examplecdp

import (
	"context"
	"encoding/json"
	"time"

	"github.com/getsphericon/integrations"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const ID = "example-cdp"

// Adapter normalizes the payloads of the sample platform.
type Adapter struct{}

// New returns the sample provider.
func New() integrations.Provider {
	adapter := Adapter{}
	return integrations.Provider{Manifest: adapter.Manifest(), EventSource: adapter}
}

func (Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId:        ID,
		DisplayName:       "Example CDP",
		IconUrl:           "https://github.githubassets.com/images/icons/emoji/unicode/1f4e1.png",
		SetupInstructions: "Post a JSON delivery to this Event source URL. Set Authorization to Bearer followed by the Key.",
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED},
		},
		SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
	}
}

type delivery struct {
	ID        string                     `json:"id"`
	Operation string                     `json:"operation"`
	Visitor   string                     `json:"visitor"`
	Person    string                     `json:"person"`
	Email     string                     `json:"email"`
	Name      string                     `json:"name"`
	At        time.Time                  `json:"at"`
	Data      map[string]json.RawMessage `json:"data"`
}

func (Adapter) NormalizeEventSource(ctx context.Context, req *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &v1.NormalizeEventSourceResponse{Results: normalizeDelivery(req.GetBody())}, nil
}

func normalizeDelivery(body []byte) []*v1.EventSourceResult {
	var envelope *struct {
		Records json.RawMessage `json:"records"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope == nil {
		return []*v1.EventSourceResult{refuse(&v1.EventSourceResult{}, "Expected a JSON delivery object", true)}
	}
	if envelope.Records == nil {
		return []*v1.EventSourceResult{normalize(body)}
	}
	var records []json.RawMessage
	if err := json.Unmarshal(envelope.Records, &records); err != nil || len(records) == 0 || len(records) > integrations.MaxEventSourceOperations {
		return []*v1.EventSourceResult{refuse(&v1.EventSourceResult{}, "Expected a nonempty records array within the batch limit", true)}
	}
	results := make([]*v1.EventSourceResult, 0, len(records))
	for _, record := range records {
		results = append(results, normalize(record))
	}
	return results
}

func normalize(body []byte) *v1.EventSourceResult {
	result := &v1.EventSourceResult{}
	var in *delivery
	if json.Unmarshal(body, &in) != nil || in == nil {
		return refuse(result, "Expected a JSON delivery object", false)
	}

	result.MessageId = in.ID
	result.UserId = in.Person
	result.AnonymousId = in.Visitor
	result.Email = in.Email
	if !in.At.IsZero() {
		result.OccurredAt = timestamppb.New(in.At)
	}

	// Identify resolves the address from traits. The result's email is diagnostic metadata.
	if in.Operation == "identify" && in.Email != "" {
		if in.Data == nil {
			in.Data = make(map[string]json.RawMessage)
		}
		email, _ := json.Marshal(in.Email)
		in.Data["email"] = email
	}

	var data []byte
	if in.Data != nil {
		var err error
		data, err = json.Marshal(in.Data)
		if err != nil {
			return refuse(result, "Expected a JSON data object", false)
		}
	}
	switch in.Operation {
	case "track":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK
		result.Operation = &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: in.Name, PropertiesJson: data}}
	case "identify":
		result.Call = v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY
		result.Operation = &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: data}}
	default:
		return refuse(result, "Expected a track or identify operation", false)
	}
	if in.ID == "" {
		return refuse(result, "A delivery ID is required", false)
	}
	return result
}

func refuse(result *v1.EventSourceResult, reason string, invalidBody bool) *v1.EventSourceResult {
	result.Operation = &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{Reason: reason, InvalidBody: invalidBody}}
	return result
}
