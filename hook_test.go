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
	return &v1.ProviderManifest{ProviderId: "hooked", DisplayName: "hooked", SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, Capabilities: []v1.Capability{
		v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_HOOK_SETUP,
	}}
}

func (p *hookProvider) ConfigureHook(_ context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	p.got.Store(req)
	return &v1.ConfigureHookResponse{Registered: req.GetAction() == v1.HookAction_HOOK_ACTION_REGISTER}, nil
}

func (*hookProvider) InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return &v1.InspectHookResponse{}, nil
}

// undeclaredHookProvider implements ConfigureHook without declaring the capability.
type undeclaredHookProvider struct{ hookProvider }

func (*undeclaredHookProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "undeclared-hook", DisplayName: "x", SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, Capabilities: []v1.Capability{v1.Capability_CAPABILITY_TELEGRAM_BOT}}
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
			if err != nil || reply.GetRegistered() || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || hooked.got.Load().GetAction() != v1.HookAction_HOOK_ACTION_RELEASE {
				t.Fatalf("release answered %v, %v", reply, err)
			}
			request.Url = "ftp://example.com/hook"
			reply, err = hook.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("want a URL that is not http(s) refused as unsupported, got %v, %v", reply, err)
			}
		})
	}
}
