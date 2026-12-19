package integrations

import (
	"context"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// SMSCallbackConfigurer checks sender access and configures callbacks. The registry calls it
// only for a provider whose manifest advertises CAPABILITY_SMS_CALLBACK_SETUP.
type SMSCallbackConfigurer interface {
	ConfigureSMSCallback(context.Context, *v1.ConfigureSMSCallbackRequest) (*v1.ConfigureSMSCallbackResponse, error)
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
