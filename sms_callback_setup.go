package integrations

import (
	"context"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// SMSCallbackConfigurer checks sender access, configures callbacks and reads where they point.
// The registry calls it only for a provider whose manifest advertises
// CAPABILITY_SMS_CALLBACK_SETUP, and registers a provider only when its manifest and its
// implementation of both methods agree.
type SMSCallbackConfigurer interface {
	ConfigureSMSCallback(context.Context, *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error)
	ReadSMSCallback(context.Context, *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error)
}

// callbackSetupPaired reports whether the provider declares the capability exactly when it
// implements the interface.
func callbackSetupPaired(provider Provider) bool {
	_, implements := provider.(SMSCallbackConfigurer)
	return implements == slices.Contains(provider.Manifest().GetCapabilities(), v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP)
}

const smsCallbackSetupTimeout = 15 * time.Second

func (r *Registry) ConfigureSMSCallback(ctx context.Context, req *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, smsCallbackSetupTimeout)
	defer cancel()
	if !validSMSCallbackSetup(req) {
		return unsupportedSMSCallbackSetup(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	configurer, ok := entry.provider.(SMSCallbackConfigurer)
	if !ok || req.GetSettingsVersion() != entry.manifest.GetSettingsVersion() ||
		!slices.Contains(entry.manifest.GetCapabilities(), v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP) {
		return unsupportedSMSCallbackSetup(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "ConfigureSMSCallback", req, configurer.ConfigureSMSCallback)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) ConfigureSMSCallback(ctx context.Context, req *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, smsCallbackSetupTimeout)
	defer cancel()
	if !validSMSCallbackSetup(req) {
		return unsupportedSMSCallbackSetup(), nil
	}
	response, err := r.client.ConfigureSMSCallback(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) ConfigureSMSCallback(ctx context.Context, req *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error) {
	configurer, ok := s.executor.(SMSCallbackConfigurer)
	if !ok {
		return unsupportedSMSCallbackSetup(), nil
	}
	response, err := configurer.ConfigureSMSCallback(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validSMSCallbackSetup(req *v1.ConfigureSMSCallbackRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || proto.Size(req) > 32<<10 {
		return false
	}
	if req.GetUrl() != "" {
		target, err := url.Parse(req.GetUrl())
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
			return false
		}
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedSMSCallbackSetup() *v1.ConfigureSMSCallbackResponse {
	return &v1.ConfigureSMSCallbackResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}

func (r *Registry) ReadSMSCallback(ctx context.Context, req *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, smsCallbackSetupTimeout)
	defer cancel()
	if !validSMSCallbackRead(req) {
		return unsupportedSMSCallbackRead(), nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	configurer, ok := entry.provider.(SMSCallbackConfigurer)
	if !ok || req.GetSettingsVersion() != entry.manifest.GetSettingsVersion() ||
		!slices.Contains(entry.manifest.GetCapabilities(), v1.Capability_CAPABILITY_SMS_CALLBACK_SETUP) {
		return unsupportedSMSCallbackRead(), nil
	}
	response, err := observeProviderCall(ctx, r, entry, "ReadSMSCallback", req, configurer.ReadSMSCallback)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if response == nil {
		return nil, errExecutorOperation
	}
	return response, nil
}

func (r *remote) ReadSMSCallback(ctx context.Context, req *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, smsCallbackSetupTimeout)
	defer cancel()
	if !validSMSCallbackRead(req) {
		return unsupportedSMSCallbackRead(), nil
	}
	response, err := r.client.ReadSMSCallback(ctx, req)
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func (s *server) ReadSMSCallback(ctx context.Context, req *v1.ReadSMSCallbackRequest) (*v1.ReadSMSCallbackResponse, error) {
	configurer, ok := s.executor.(SMSCallbackConfigurer)
	if !ok {
		return unsupportedSMSCallbackRead(), nil
	}
	response, err := configurer.ReadSMSCallback(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func validSMSCallbackRead(req *v1.ReadSMSCallbackRequest) bool {
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 || proto.Size(req) > 32<<10 {
		return false
	}
	_, err := proto.Marshal(req)
	return err == nil
}

func unsupportedSMSCallbackRead() *v1.ReadSMSCallbackResponse {
	return &v1.ReadSMSCallbackResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}
}
