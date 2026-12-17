package examplecdp_test

import (
	"context"
	"fmt"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/examples/examplecdp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
