package integrations

import (
	"context"
	"net/url"
	"regexp"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

var whatsAppPhone = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// WhatsAppExecutor sends one approved WhatsApp marketing template. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type WhatsAppExecutor interface {
	SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error)
}

func refuseWhatsApp(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func checkWhatsApp(req *v1.SendWhatsAppRequest) *v1.SendWhatsAppResponse {
	// Protobuf requires UTF-8 for strings. Refuse alike before a provider or the codec sees it.
	if _, err := proto.Marshal(req); err != nil {
		return refuseWhatsApp(v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	template := req.GetTemplate()
	valid := req.GetProviderId() != "" && req.GetSettingsVersion() != 0 && whatsAppPhone.MatchString(req.GetTo()) &&
		template.GetName() != "" && template.GetLanguage() != "" && namedAlike(template.GetBodyParameters())
	if media := template.GetHeaderMedia(); valid && media != nil {
		link, err := url.Parse(media.GetLink())
		valid = err == nil && link.Scheme == "https" && link.Host != "" &&
			media.GetKind() != v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_UNSPECIFIED
	}
	if !valid {
		return refuseWhatsApp(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION)
	}
	return nil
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

func (r *Registry) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkWhatsApp(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	entry := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	sender, ok := entry.provider.(WhatsAppExecutor)
	if !ok || !ReadsSettings(entry.manifest, req.GetSettingsVersion()) {
		return refuseWhatsApp(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := observeProviderCall(ctx, r, entry, "SendWhatsApp", req, sender.SendWhatsApp)
	return result, safeOperationError(err)
}

func (r *remote) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := checkWhatsApp(req); refusal != nil {
		return refusal, nil
	}
	// Commit the RPC when the request is sent so a retry policy cannot replay it.
	result, err := r.client.SendWhatsApp(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return result, nil
}

func (s *server) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	if refusal := checkWhatsApp(req); refusal != nil {
		return refusal, nil
	}
	sender, ok := s.executor.(WhatsAppExecutor)
	if !ok {
		return refuseWhatsApp(v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, v1.FailureKind_FAILURE_KIND_UNSUPPORTED), nil
	}
	result, err := sender.SendWhatsApp(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return result, nil
}
