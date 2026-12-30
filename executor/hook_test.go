package executor_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// hookProvider declares hook setup and answers a registration with the URL and secret it was given.
type hookProvider struct {
	got atomic.Pointer[v1.ConfigureHookRequest]
}

func (p *hookProvider) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), Hooks: p}
}

func (*hookProvider) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{ProviderId: "hooked", DisplayName: "hooked", SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, Capabilities: []v1.Capability{
		v1.Capability_CAPABILITY_HOOK_SETUP,
	}}
}

func (p *hookProvider) ConfigureHook(_ context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	p.got.Store(req)
	return &v1.ConfigureHookResponse{Registered: req.GetAction() == v1.HookAction_HOOK_ACTION_REGISTER}, nil
}

func (*hookProvider) InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return &v1.InspectHookResponse{}, nil
}

func TestConfigureHookRegistersAndReleasesThroughTheAdapter(t *testing.T) {
	hooked := &hookProvider{}
	registry := executor.NewRegistry()
	if err := registry.Register(hooked.provider()); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			request := &v1.ConfigureHookRequest{
				Account: &v1.Account{ProviderId: "hooked", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"token": "t"})}, Capability: v1.Capability_CAPABILITY_TELEGRAM_BOT,
				Action: v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/hooks/abc", Secret: "s", DiscardPending: true,
			}
			reply, err := executor.ConfigureHook(t.Context(), request)
			if err != nil || !reply.GetRegistered() || hooked.got.Load().GetSecret() != "s" || !hooked.got.Load().GetDiscardPending() {
				t.Fatalf("registration answered %v, %v, adapter saw %v", reply, err, hooked.got.Load())
			}
			request.Action = v1.HookAction_HOOK_ACTION_RELEASE
			reply, err = executor.ConfigureHook(t.Context(), request)
			if err != nil || reply.GetRegistered() || reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || hooked.got.Load().GetAction() != v1.HookAction_HOOK_ACTION_RELEASE {
				t.Fatalf("release answered %v, %v", reply, err)
			}
			request.Url = "ftp://example.com/hook"
			if reply, err = executor.ConfigureHook(t.Context(), request); !errors.Is(err, integrations.ErrInvalidRequest) {
				t.Fatalf("want a URL that is not http(s) taken for a bad request, got %v, %v", reply, err)
			}
		})
	}
}
