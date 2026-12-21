package examplecdp_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/examples/examplecdp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func Example() {
	registry := integrations.NewRegistry()
	if err := registry.Register(examplecdp.Provider{}); err != nil {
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
	registry := integrations.NewRegistry()
	if err := registry.Register(examplecdp.Provider{}); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{
		"embedded": registry, "grpc": integrationstest.Remote(t, registry),
	} {
		t.Run(mode, func(t *testing.T) {
			normalizer := executor.(integrations.EventSourceNormalizer)
			res, err := normalizer.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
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
