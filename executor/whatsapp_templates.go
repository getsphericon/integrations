package executor

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
)

const (
	// Above gRPC's 4 MiB: 6000 templates, which Meta allows an account, pass it.
	templatesResponseLimit = 32 << 20
)

var listWhatsAppTemplates = operation[integrations.WhatsAppTemplateLister, *v1.ListWhatsAppTemplatesRequest, *v1.ListWhatsAppTemplatesResponse]{
	name: "ListWhatsAppTemplates", timeout: integrations.TemplatesTimeout,
	to:     reachedAccount,
	of:     func(p integrations.Provider) integrations.WhatsAppTemplateLister { return p.WhatsAppTemplates },
	method: integrations.WhatsAppTemplateLister.ListWhatsAppTemplates, rpc: v1.ExecutorV6ServiceClient.ListWhatsAppTemplates,
	options:  []grpc.CallOption{grpc.MaxCallRecvMsgSize(templatesResponseLimit)},
	declared: withCapability(v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES),
	refuse: withIssue(func(issue *v1.Issue) *v1.ListWhatsAppTemplatesResponse {
		return &v1.ListWhatsAppTemplatesResponse{Issue: issue}
	}),
}

func (r *Registry) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return listWhatsAppTemplates.run(ctx, r, req)
}

func (r *remote) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return listWhatsAppTemplates.call(ctx, r, req)
}

func (s *server) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return listWhatsAppTemplates.serve(ctx, s.executor, req)
}
