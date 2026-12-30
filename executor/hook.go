package executor

import (
	"context"
	"net/url"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var configureHook = operation[integrations.HookConfigurer, *v1.ConfigureHookRequest, *v1.ConfigureHookResponse]{
	name: "ConfigureHook", timeout: integrations.HookSetupTimeout,
	to:     reachedAccount,
	of:     func(p integrations.Provider) integrations.HookConfigurer { return p.Hooks },
	method: integrations.HookConfigurer.ConfigureHook, rpc: v1.ExecutorV6ServiceClient.ConfigureHook,
	declared: withCapability(v1.Capability_CAPABILITY_HOOK_SETUP),
	refuse:   withIssue(func(issue *v1.Issue) *v1.ConfigureHookResponse { return &v1.ConfigureHookResponse{Issue: issue} }),
	check:    invalidUnless(validHookSetup),
}

var inspectHook = operation[integrations.HookConfigurer, *v1.InspectHookRequest, *v1.InspectHookResponse]{
	name: "InspectHook", timeout: integrations.HookSetupTimeout,
	to:     reachedAccount,
	of:     func(p integrations.Provider) integrations.HookConfigurer { return p.Hooks },
	method: integrations.HookConfigurer.InspectHook, rpc: v1.ExecutorV6ServiceClient.InspectHook,
	declared: withCapability(v1.Capability_CAPABILITY_HOOK_SETUP),
	refuse:   withIssue(func(issue *v1.Issue) *v1.InspectHookResponse { return &v1.InspectHookResponse{Issue: issue} }),
}

// ConfigureHook asks the provider to register or release a hook it owns.
func (r *Registry) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	return configureHook.run(ctx, r, req)
}

func (r *remote) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	return configureHook.call(ctx, r, req)
}

func (s *server) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	return configureHook.serve(ctx, s.executor, req)
}

func (r *Registry) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return inspectHook.run(ctx, r, req)
}

func (r *remote) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return inspectHook.call(ctx, r, req)
}

func (s *server) InspectHook(ctx context.Context, req *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return inspectHook.serve(ctx, s.executor, req)
}

func validHookSetup(req *v1.ConfigureHookRequest) bool {
	switch req.GetAction() {
	case v1.HookAction_HOOK_ACTION_REGISTER:
		return validHookURL(req.GetUrl()) && (req.GetPreviousUrl() == "" || validHookURL(req.GetPreviousUrl()))
	case v1.HookAction_HOOK_ACTION_RELEASE:
		return validHookURL(req.GetUrl()) && req.GetPreviousUrl() == ""
	default:
		return false
	}
}

func validHookURL(value string) bool {
	target, err := url.Parse(value)
	return err == nil && (target.Scheme == "http" || target.Scheme == "https") &&
		target.Hostname() != "" && target.User == nil && target.Fragment == ""
}
