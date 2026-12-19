package integrations_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

type callbackSetupProvider struct {
	id           string
	capabilities []v1.Capability
	calls        *atomic.Int32
}

func (p callbackSetupProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: p.id, DisplayName: p.id, SettingsVersion: 1, Capabilities: p.capabilities}
}

func (p callbackSetupProvider) ConfigureSMSCallback(context.Context, *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	p.calls.Add(1)
	return &v1.ConfigureSMSCallbackResponse{Registered: true}, nil
}

func TestCallbackSetupRunsOnlyForAdaptersThatAdvertiseIt(t *testing.T) {
	var advertisedCalls, silentCalls atomic.Int32
	registry := integrations.NewRegistry()
	for _, provider := range []callbackSetupProvider{
		{id: "advertised", calls: &advertisedCalls, capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP,
		}},
		{id: "silent", calls: &silentCalls, capabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND}},
	} {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			setup, ok := executor.(integrations.SMSCallbackConfigurer)
			if !ok {
				t.Fatal("want the executor to configure SMS callbacks")
			}
			request := func(id string) *v1.ConfigureSMSCallbackRequest {
				return &v1.ConfigureSMSCallbackRequest{ProviderId: id, SettingsVersion: 1, Url: "https://example.com/hooks/fixture"}
			}
			response, err := setup.ConfigureSMSCallback(t.Context(), request("silent"))
			if err != nil || response.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED || response.GetRegistered() {
				t.Fatalf("want unsupported for an adapter without the capability, got %v, %v", response, err)
			}
			response, err = setup.ConfigureSMSCallback(t.Context(), request("advertised"))
			if err != nil || !response.GetRegistered() {
				t.Fatalf("want registration for an adapter with the capability, got %v, %v", response, err)
			}
		})
	}
	if silentCalls.Load() != 0 || advertisedCalls.Load() != 2 {
		t.Fatalf("want only the advertising adapter called, got silent %d, advertised %d", silentCalls.Load(), advertisedCalls.Load())
	}
}
