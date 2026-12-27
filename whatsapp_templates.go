package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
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

var listWhatsAppTemplates = operation[WhatsAppTemplateLister, *v1.ListWhatsAppTemplatesRequest, *v1.ListWhatsAppTemplatesResponse]{
	name: "ListWhatsAppTemplates", timeout: templatesTimeout,
	of:     func(p Provider) WhatsAppTemplateLister { return p.WhatsAppTemplates },
	method: WhatsAppTemplateLister.ListWhatsAppTemplates, rpc: v1.ExecutorV6ServiceClient.ListWhatsAppTemplates,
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
