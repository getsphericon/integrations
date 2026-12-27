package integrations

import (
	"context"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// HookConfigurer registers a sender's hook URL at the provider and releases it. The registry calls it
// only for a provider whose manifest advertises CAPABILITY_HOOK_SETUP, and registers a provider only
// when its manifest and its implementation agree.
type HookConfigurer interface {
	ConfigureHook(context.Context, *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error)
	InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error)
}

// hookSetupPaired reports whether the provider declares the capability exactly when it implements
// the interface.
func hookSetupPaired(provider Provider) bool {
	_, implements := provider.(HookConfigurer)
	return implements == slices.Contains(provider.Manifest().GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
}

const hookSetupTimeout = 15 * time.Second

// ConfigureHook asks the provider to register or release a hook it owns.
func (r *Registry) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, hookSetupTimeout)
	defer cancel()
	if !validHookSetup(req) {
		return unsupportedHookSetup(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	if entry.provider == nil || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return unsupportedHookSetup(), nil
	}
	configurer, ok := entry.provider.(HookConfigurer)
	if !ok {
		return unsupportedHookSetup(), nil
	}
	reply, err := observeProviderCall(ctx, r, entry, "ConfigureHook", req, configurer.ConfigureHook)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if reply == nil {
		return nil, errExecutorOperation
	}
	return reply, nil
}

func (r *remote) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, hookSetupTimeout)
	defer cancel()
	if !validHookSetup(req) {
		return unsupportedHookSetup(), nil
	}
	response, err := r.client.ConfigureHook(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	configurer, ok := s.executor.(HookConfigurer)
	if !ok {
		return unsupportedHookSetup(), nil
	}
	response, err := configurer.ConfigureHook(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validHookSetup(req *v1.ConfigureHookRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || proto.Size(req) > 32<<10 ||
		(req.GetAction() != v1.HookAction_HOOK_ACTION_REGISTER && req.GetAction() != v1.HookAction_HOOK_ACTION_RELEASE) {
		return false
	}
	if !validHookURL(req.GetUrl()) || (req.GetPreviousUrl() != "" &&
		(req.GetAction() != v1.HookAction_HOOK_ACTION_REGISTER || !validHookURL(req.GetPreviousUrl()))) {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func validHookURL(value string) bool {
	target, err := url.Parse(value)
	return err == nil && (target.Scheme == "http" || target.Scheme == "https") &&
		target.Hostname() != "" && target.User == nil && target.Fragment == ""
}

func unsupportedHookSetup() *v1.ConfigureHookResponse {
	return &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}

func (r *Registry) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, hookSetupTimeout)
	defer cancel()
	if !validHookInspection(req) {
		return unsupportedHookInspection(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	configurer, ok := entry.provider.(HookConfigurer)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) ||
		!slices.Contains(entry.manifest.GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP) {
		return unsupportedHookInspection(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "InspectHook", req, configurer.InspectHook)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, hookSetupTimeout)
	defer cancel()
	if !validHookInspection(req) {
		return unsupportedHookInspection(), nil
	}
	response, err := r.client.InspectHook(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	configurer, ok := s.executor.(HookConfigurer)
	if !ok {
		return unsupportedHookInspection(), nil
	}
	response, err := configurer.InspectHook(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validHookInspection(req *v1.InspectHookRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedHookInspection() *v1.InspectHookResponse {
	return &v1.InspectHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
}
