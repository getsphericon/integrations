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
}

// hookSetupPaired reports whether the provider declares the capability exactly when it implements
// the interface.
func hookSetupPaired(provider Provider) bool {
	_, implements := provider.(HookConfigurer)
	return implements == slices.Contains(provider.Manifest().GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
}

const hookSetupTimeout = 15 * time.Second

// ConfigureHook asks the provider to register or release the hook. A provider that declares
// CAPABILITY_SMS_CALLBACK_SETUP and no hook setup of its own answers a registration through its
// callback setup, so every provider that points a sender at a URL is reached by this one operation.
func (r *Registry) ConfigureHook(ctx context.Context, req *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, hookSetupTimeout)
	defer cancel()
	if !validHookSetup(req) {
		return unsupportedHookSetup(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	if entry.provider == nil || req.GetSettingsVersion() != entry.manifest.GetSettingsVersion() {
		return unsupportedHookSetup(), nil
	}
	capabilities := entry.manifest.GetCapabilities()
	if configurer, ok := entry.provider.(HookConfigurer); ok && slices.Contains(capabilities, v1.Capability_CAPABILITY_HOOK_SETUP) {
		response, err := observeProviderCall(ctx, r, entry, "ConfigureHook", req, configurer.ConfigureHook)
		if err != nil {
			return nil, safeOperationError(err)
		}
		if response == nil {
			return nil, errExecutorOperation
		}
		return response, nil
	}
	callbacks, ok := entry.provider.(SMSCallbackConfigurer)
	if !ok || req.GetAction() != v1.HookAction_HOOK_ACTION_REGISTER || !slices.Contains(capabilities, v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP) {
		return unsupportedHookSetup(), nil
	}
	reply, err := observeProviderCall(ctx, r, entry, "ConfigureSMSCallback", &v1.ConfigureSMSCallbackRequest{
		ProviderId: req.GetProviderId(), SettingsVersion: req.GetSettingsVersion(),
		Credentials: req.GetCredentials(), Settings: req.GetSettings(), Url: req.GetUrl(),
	}, callbacks.ConfigureSMSCallback)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if reply == nil {
		return nil, errExecutorOperation
	}
	return &v1.ConfigureHookResponse{Issue: reply.GetIssue(), Registered: reply.GetRegistered(), ErrorCode: reply.GetErrorCode()}, nil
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
	target, err := url.Parse(req.GetUrl())
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return false
	}
	_, err = proto.Marshal(req)
	return err == nil
}

func unsupportedHookSetup() *v1.ConfigureHookResponse {
	return &v1.ConfigureHookResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
