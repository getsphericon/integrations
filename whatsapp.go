package integrations

import (
	"context"
	"net/url"
	"regexp"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var whatsAppPhone = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// WhatsAppExecutor sends one approved WhatsApp marketing template. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type WhatsAppExecutor interface {
	SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error)
}

var sendWhatsApp = operation[WhatsAppExecutor, *v1.SendWhatsAppRequest, *v1.SendWhatsAppResponse]{
	name: "SendWhatsApp", timeout: sendTimeout,
	of:     func(p Provider) WhatsAppExecutor { return p.WhatsApp },
	method: WhatsAppExecutor.SendWhatsApp, rpc: v1.ExecutorV6ServiceClient.SendWhatsApp,
	declared: withCapability(v1.Capability_CAPABILITY_WHATSAPP_SEND),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendWhatsAppResponse {
		return &v1.SendWhatsAppResponse{Outcome: outcome, Diagnostic: diagnostic, FailureKind: kind}
	}),
	check: invalidUnless(validWhatsApp),
}

func (r *Registry) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	return sendWhatsApp.run(ctx, r, req)
}

func (r *remote) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	return sendWhatsApp.call(ctx, r, req)
}

func (s *server) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	return sendWhatsApp.serve(ctx, s.executor, req)
}

func validWhatsApp(req *v1.SendWhatsAppRequest) bool {
	template := req.GetTemplate()
	if !whatsAppPhone.MatchString(req.GetTo()) || template.GetName() == "" || template.GetLanguage() == "" ||
		!namedAlike(template.GetBodyParameters()) {
		return false
	}
	media := template.GetHeaderMedia()
	if media == nil {
		return true
	}
	link, err := url.Parse(media.GetLink())
	return err == nil && link.Scheme == "https" && link.Host != "" &&
		media.GetKind() != v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_UNSPECIFIED
}

// namedAlike reports whether all the parameters have names or none does: a template has one format.
func namedAlike(parameters []*v1.WhatsAppParameter) bool {
	for _, p := range parameters {
		if (p.GetName() == "") != (parameters[0].GetName() == "") {
			return false
		}
	}
	return true
}
