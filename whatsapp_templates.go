package integrations

import (
	"context"
	"errors"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const (
	// An account's list is read page by page, up to thousands of templates.
	templatesTimeout = time.Minute
	// Above gRPC's 4 MiB: 6000 templates, which Meta allows an account, pass it.
	templatesResponseLimit = 32 << 20
)

// WhatsAppTemplateLister reads every template of the Messaging account behind a sender. It changes
// nothing, so a call that failed can be made again.
type WhatsAppTemplateLister interface {
	ListWhatsAppTemplates(context.Context, *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error)
}

// whatsAppTemplatesPaired refuses a manifest that declares the capability without its operation.
func whatsAppTemplatesPaired(provider Provider, manifest *v1.ProviderManifest) error {
	_, implements := provider.(WhatsAppTemplateLister)
	if !implements && slices.Contains(manifest.GetCapabilities(), v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES) {
		return errors.New("missing the operation for WhatsApp templates")
	}
	return nil
}

func refuseTemplates(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.ListWhatsAppTemplatesResponse {
	return &v1.ListWhatsAppTemplatesResponse{Diagnostic: diagnostic, FailureKind: kind}
}

func checkTemplatesRequest(req *v1.ListWhatsAppTemplatesRequest) *v1.ListWhatsAppTemplatesResponse {
	if _, err := proto.Marshal(req); err != nil {
		return refuseTemplates(v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	if req.GetProviderId() == "" || req.GetSettingsVersion() == 0 {
		return refuseTemplates(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	return nil
}

func (r *Registry) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, templatesTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkTemplatesRequest(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	lister, ok := entry.provider.(WhatsAppTemplateLister)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return refuseTemplates(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "ListWhatsAppTemplates", req, lister.ListWhatsAppTemplates)
	if err != nil {
		return nil, safeOperationError(err)
	}
	if result == nil {
		return nil, errExecutorOperation
	}
	return result, nil
}

func (r *remote) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, templatesTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkTemplatesRequest(req); refusal != nil {
		return refusal, nil
	}
	result, err := r.client.ListWhatsAppTemplates(ctx, req, grpc.MaxCallRecvMsgSize(templatesResponseLimit))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	lister, ok := s.executor.(WhatsAppTemplateLister)
	if !ok {
		return refuseTemplates(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := lister.ListWhatsAppTemplates(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
