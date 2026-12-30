package executor

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const maxEmailRequestBytes = 4 << 20

var sendEmail = operation[integrations.EmailExecutor, *v1.SendEmailRequest, *v1.SendEmailResponse]{
	name: "SendEmail", timeout: integrations.SendTimeout, limit: maxEmailRequestBytes,
	to:     reachedAccount,
	of:     func(p integrations.Provider) integrations.EmailExecutor { return p.Email },
	method: integrations.EmailExecutor.SendEmail, rpc: v1.ExecutorV6ServiceClient.SendEmail,
	declared: withCapability(v1.Capability_CAPABILITY_EMAIL_SEND),
	refuse: withRefusal(func(outcome v1.SendOutcome, diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendEmailResponse {
		return &v1.SendEmailResponse{Outcome: outcome, Diagnostic: diagnostic, FailureKind: kind}
	}),
	check: func(req *v1.SendEmailRequest) v1.Diagnostic {
		switch {
		case len(req.GetMime()) > integrations.MaxEmailMIMEBytes:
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
