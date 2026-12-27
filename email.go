package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// MaxEmailMIMEBytes leaves room for the envelope and credentials within gRPC's
// default 4 MiB receive limit. The same bound applies to embedded execution.
const MaxEmailMIMEBytes = 3 << 20

const maxEmailRequestBytes = 4 << 20

// EmailExecutor delivers a caller-built MIME message. An execution error leaves
// acceptance unknown. Callers must not replay such a request.
type EmailExecutor interface {
	SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error)
}

var sendEmail = operation[EmailExecutor, *v1.SendEmailRequest, *v1.SendEmailResponse]{
	name: "SendEmail", timeout: sendTimeout, limit: maxEmailRequestBytes,
	of:     func(p Provider) EmailExecutor { return p.Email },
	method: EmailExecutor.SendEmail, rpc: v1.ExecutorV6ServiceClient.SendEmail,
	declared: withCapability(v1.Capability_CAPABILITY_EMAIL_SEND),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendEmailResponse {
		return &v1.SendEmailResponse{Outcome: outcome, Diagnostic: diagnostic, FailureKind: kind}
	}),
	check: func(req *v1.SendEmailRequest) v1.Diagnostic {
		switch {
		case len(req.GetMime()) > MaxEmailMIMEBytes:
			return v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE
		case len(req.GetMime()) == 0 || req.GetEnvelopeFrom() == "" || len(req.GetEnvelopeTo()) == 0:
			return v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST
		default:
			return v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED
		}
	},
}

func (r *Registry) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	return sendEmail.run(ctx, r, req)
}

func (r *remote) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	return sendEmail.call(ctx, r, req)
}

func (s *server) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	return sendEmail.serve(ctx, s.executor, req)
}
