package executor

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var sendSMS = operation[integrations.SMSExecutor, *v1.SendSMSRequest, *v1.SendSMSResponse]{
	name: "SendSMS", timeout: integrations.SendTimeout,
	to:     reachedAccount,
	of:     func(p integrations.Provider) integrations.SMSExecutor { return p.SMS },
	method: integrations.SMSExecutor.SendSMS, rpc: v1.ExecutorV6ServiceClient.SendSMS,
	declared: withCapability(v1.Capability_CAPABILITY_SMS_SEND),
	refuse: withRefusal(func(result *v1.SendResult) *v1.SendSMSResponse {
		return &v1.SendSMSResponse{Result: result}
	}),
	sound: validSendWithID,
}

func (r *Registry) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return sendSMS.run(ctx, r, req)
}

func (r *remote) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return sendSMS.call(ctx, r, req)
}

func (s *server) SendSMS(ctx context.Context, req *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return sendSMS.serve(ctx, s.executor, req)
}
