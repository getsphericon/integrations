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

func (p callbackSetupProvider) ReadSMSCallback(context.Context, *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error) {
	p.calls.Add(1)
	return &v1.ReadSMSCallbackResponse{Url: "https://example.com/hooks/fixture"}, nil
}

// halfCallbackProvider declares the capability and writes, but cannot read.
type halfCallbackProvider struct{ capabilities []v1.Capability }

func (p halfCallbackProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "half", DisplayName: "half", SettingsVersion: 1, Capabilities: p.capabilities}
}

func (halfCallbackProvider) ConfigureSMSCallback(context.Context, *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	return &v1.ConfigureSMSCallbackResponse{Registered: true}, nil
}

// undeclaredCallbackProvider implements both methods without declaring the capability.
type undeclaredCallbackProvider struct{ callbackSetupProvider }

// bareProvider declares the capability and implements neither method.
type bareProvider struct{}

func (bareProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "bare", DisplayName: "bare", SettingsVersion: 1, Capabilities: []v1.Capability{
		v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP,
	}}
}

func TestRegistryPairsCallbackSetupCapabilityWithBothMethods(t *testing.T) {
	declared := []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP}
	for name, provider := range map[string]integrations.Provider{
		"declared without the read":       halfCallbackProvider{capabilities: declared},
		"declared without either method":  bareProvider{},
		"implemented without declaration": undeclaredCallbackProvider{callbackSetupProvider{id: "undeclared", calls: &atomic.Int32{}, capabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND}}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := integrations.NewRegistry().Register(provider); err == nil {
				t.Fatal("want the registry to refuse the adapter")
			}
		})
	}
}

// silentProvider declares no callback setup and implements none.
type silentProvider struct{}

func (silentProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "silent", DisplayName: "silent", SettingsVersion: 1, Capabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND}}
}

func TestCallbackSetupRunsOnlyForAdaptersThatAdvertiseIt(t *testing.T) {
	var advertisedCalls, silentCalls atomic.Int32
	registry := integrations.NewRegistry()
	for _, provider := range []integrations.Provider{
		callbackSetupProvider{id: "advertised", calls: &advertisedCalls, capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP,
		}},
		silentProvider{},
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
			read := func(id string) (*v1.ReadSMSCallbackResponse, error) {
				return setup.ReadSMSCallback(t.Context(), &v1.ReadSMSCallbackRequest{ProviderId: id, SettingsVersion: 1})
			}
			unread, err := read("silent")
			if err != nil || unread.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED || unread.GetUrl() != "" {
				t.Fatalf("want unsupported read for an adapter without the capability, got %v, %v", unread, err)
			}
			read1, err := read("advertised")
			if err != nil || read1.GetUrl() != "https://example.com/hooks/fixture" {
				t.Fatalf("want a read for an adapter with the capability, got %v, %v", read1, err)
			}
		})
	}
	if silentCalls.Load() != 0 || advertisedCalls.Load() != 4 {
		t.Fatalf("want only the advertising adapter called, got silent %d, advertised %d", silentCalls.Load(), advertisedCalls.Load())
	}
}
