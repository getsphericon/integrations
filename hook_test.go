package integrations_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// hookProvider declares hook setup and answers a registration with the URL and secret it was given.
type hookProvider struct {
	got atomic.Pointer[v1.ConfigureHookRequest]
}

func (*hookProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "hooked", DisplayName: "hooked", SettingsVersion: 1, Capabilities: []v1.Capability{
		v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_HOOK_SETUP,
	}}
}

func (p *hookProvider) ConfigureHook(_ context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	p.got.Store(req)
	return &v1.ConfigureHookResponse{Registered: req.GetAction() == v1.HookAction_HOOK_ACTION_REGISTER}, nil
}

// undeclaredHookProvider implements ConfigureHook without declaring the capability.
type undeclaredHookProvider struct{ hookProvider }

func (*undeclaredHookProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "undeclared-hook", DisplayName: "x", SettingsVersion: 1, Capabilities: []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT}}
}

func TestRegistryPairsHookSetupCapabilityWithItsMethod(t *testing.T) {
	if err := integrations.NewRegistry().Register(&undeclaredHookProvider{}); err == nil {
		t.Fatal("want the registry to refuse an adapter that implements hook setup without declaring it")
	}
}

func TestConfigureHookRegistersAndReleasesThroughTheAdapter(t *testing.T) {
	hooked := &hookProvider{}
	registry := integrations.NewRegistry()
	if err := registry.Register(hooked); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			hook, ok := executor.(integrations.HookConfigurer)
			if !ok {
				t.Fatal("want the executor to configure hooks")
			}
			request := &v1.ConfigureHookRequest{
				ProviderId: "hooked", SettingsVersion: 1, Credentials: map[string]string{"token": "t"}, Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT,
				Action: v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc", Secret: "s", DiscardPending: true,
			}
			reply, err := hook.ConfigureHook(t.Context(), request)
			if err != nil || !reply.GetRegistered() || hooked.got.Load().GetSecret() != "s" || !hooked.got.Load().GetDiscardPending() {
				t.Fatalf("registration answered %v, %v, adapter saw %v", reply, err, hooked.got.Load())
			}
			request.Action = v1.HookAction_HOOK_ACTION_RELEASE
			reply, err = hook.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetRegistered() || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED || hooked.got.Load().GetAction() != v1.HookAction_HOOK_ACTION_RELEASE {
				t.Fatalf("release answered %v, %v", reply, err)
			}
			request.Url = "ftp://example.com/hook"
			reply, err = hook.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED {
				t.Fatalf("want a URL that is not http(s) refused as unsupported, got %v, %v", reply, err)
			}
		})
	}
}

func TestConfigureHookRegistersAnSMSCallbackThroughItsCallbackSetup(t *testing.T) {
	var calls atomic.Int32
	registry := integrations.NewRegistry()
	if err := registry.Register(callbackSetupProvider{id: "sms", calls: &calls, capabilities: []v1.Capability{
		v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(silentProvider{}); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			hook := executor.(integrations.HookConfigurer)
			request := func(id string, action v1.HookAction) *v1.ConfigureHookRequest {
				return &v1.ConfigureHookRequest{ProviderId: id, SettingsVersion: 1, Action: action, Url: "https://example.com/hooks/abc"}
			}
			reply, err := hook.ConfigureHook(t.Context(), request("sms", v1.HookAction_HOOK_ACTION_REGISTER))
			if err != nil || !reply.GetRegistered() {
				t.Fatalf("want an SMS callback registered through the hook operation, got %v, %v", reply, err)
			}
			reply, err = hook.ConfigureHook(t.Context(), request("sms", v1.HookAction_HOOK_ACTION_RELEASE))
			if err != nil || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED {
				t.Fatalf("want a release unsupported where the provider only sets callbacks, got %v, %v", reply, err)
			}
			reply, err = hook.ConfigureHook(t.Context(), request("silent", v1.HookAction_HOOK_ACTION_REGISTER))
			if err != nil || reply.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED {
				t.Fatalf("want a provider with no hook unsupported, got %v, %v", reply, err)
			}
		})
	}
}
