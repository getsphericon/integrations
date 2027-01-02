package examplecdp_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/examples/examplecdp"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
)

func Example() {
	registry := executor.NewRegistry()
	if err := registry.Register(examplecdp.New()); err != nil {
		panic(err)
	}
	ctx := context.Background()
	manifests, err := registry.ListProviders(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Println(manifests[0].GetProviderId(), manifests[0].GetDisplayName())
	out, err := registry.NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{
		ProviderId: examplecdp.ID, SettingsVersion: 1,
		Body: []byte(`{"id":"msg-1","operation":"track","visitor":"visitor-1","name":"Demo viewed","data":{"amount":9007199254740993}}`),
	})
	if err != nil {
		panic(err)
	}
	track := out.GetResults()[0]
	fmt.Println(track.GetMessageId(), track.GetAnonymousId(), track.GetTrack().GetAction())
	fmt.Println(string(track.GetTrack().GetPropertiesJson()))

	out, err = registry.NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{
		ProviderId: examplecdp.ID, SettingsVersion: 1,
		Body: []byte(`{"id":"msg-2","operation":"identify","visitor":"visitor-1","person":"person-1","email":"person@example.com","data":{"firstName":"Pat"}}`),
	})
	if err != nil {
		panic(err)
	}
	identify := out.GetResults()[0]
	fmt.Println(identify.GetMessageId(), identify.GetUserId(), identify.GetEmail())
	fmt.Println(string(identify.GetIdentify().GetTraitsJson()))

	// Output:
	// example-cdp Example CDP
	// msg-1 visitor-1 Demo viewed
	// {"amount":9007199254740993}
	// msg-2 person-1 person@example.com
	// {"email":"person@example.com","firstName":"Pat"}
}

func TestDeliveryContract(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(examplecdp.New()); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{
		"embedded": registry, "grpc": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			res, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
				ProviderId: examplecdp.ID, SettingsVersion: 1,
				Body: []byte(`{"records":[{"id":"first","operation":"track","visitor":"shared","name":"Visited"},{"id":"invalid","operation":"unknown"},{"id":"last","operation":"identify","visitor":"shared","person":"member","email":"member@example.com"}]}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			items := res.GetResults()
			if len(items) != 3 || items[0].GetTrack().GetAction() != "Visited" ||
				items[1].GetRefusal().GetReason() != "Expected a track or identify operation" ||
				items[2].GetIdentify() == nil || items[2].GetAnonymousId() != "shared" || items[2].GetUserId() != "member" {
				t.Fatalf("expected ordered Track, refusal and Identify from fixture delivery, received %v", items)
			}
		})
	}
}

func TestDeliveryRefusalsCarryACode(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(examplecdp.New()); err != nil {
		t.Fatal(err)
	}
	overLimit := jsontest.Of(map[string]any{
		"records": slices.Repeat([]any{map[string]any{}}, integrations.MaxEventSourceOperations+1),
	})
	for mode, executor := range map[string]integrations.Executor{
		"embedded": registry, "grpc": integrationstest.Remote(t, registry),
	} {
		for name, test := range map[string]struct {
			body  string
			code  v1.EventSourceRefusalCode
			field string
			limit uint32
		}{
			"not JSON":               {body: `{`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BODY_NOT_JSON},
			"not an object":          {body: `7`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNEXPECTED_BODY},
			"bare array":             {body: `[{"operation":"track"}]`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNEXPECTED_BODY},
			"empty records":          {body: `{"records":[]}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_BATCH},
			"records over the limit": {body: overLimit, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_BATCH_TOO_LARGE, limit: 100},
			"record not an object":   {body: `{"records":[7]}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_MESSAGE_NOT_OBJECT},
			"record is null":         {body: `{"records":[null]}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_MESSAGE_NOT_OBJECT},
			"unreadable time":        {body: `{"id":"m","operation":"track","at":"yesterday"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME, field: "at"},
			"time not a string":      {body: `{"id":"m","operation":"track","at":7}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_TIME, field: "at"},
			"ID not a string":        {body: `{"id":7,"operation":"track"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_FIELD, field: "id"},
			"key in another case":    {body: `{"ID":7,"operation":"track"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_FIELD, field: "id"},
			"data not an object":     {body: `{"id":"m","operation":"track","data":[]}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_INVALID_FIELD, field: "data"},
			"no operation":           {body: `{"id":"m"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_TYPE},
			"unknown operation":      {body: `{"id":"m","operation":"merge"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_UNKNOWN_TYPE},
			"no ID":                  {body: `{"operation":"track"}`, code: v1.EventSourceRefusalCode_EVENT_SOURCE_REFUSAL_CODE_NO_MESSAGE_ID},
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				res, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
					ProviderId: examplecdp.ID, SettingsVersion: 1, Body: []byte(test.body),
				})
				if err != nil || len(res.GetResults()) != 1 {
					t.Fatalf("expected one result: %v, %v", res, err)
				}
				refusal := res.GetResults()[0].GetRefusal()
				if refusal.GetCode() != test.code || refusal.GetField() != test.field || refusal.GetLimit() != test.limit {
					t.Fatalf("expected %v with the field %q and the limit %d, got %v", test.code, test.field, test.limit, refusal)
				}
			})
		}
	}
}
