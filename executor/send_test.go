package executor_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// sender answers every send with the result and the message id that a test gives it.
type sender struct {
	result *v1.SendResult
	id     string
}

func (s *sender) SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return &v1.SendSMSResponse{Result: s.result, MessageId: s.id}, nil
}

func (s *sender) SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	return &v1.SendEmailResponse{Result: s.result, MessageId: s.id}, nil
}

func (s *sender) SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	return &v1.SendWhatsAppResponse{Result: s.result, MessageId: s.id}, nil
}

func (s *sender) SendMobilePush(context.Context, *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	return &v1.SendMobilePushResponse{Result: s.result, MessageId: s.id}, nil
}

func (s *sender) SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	return &v1.SendTelegramResponse{Result: s.result, MessageId: s.id}, nil
}

func (s *sender) AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	return &v1.AcknowledgeTelegramResponse{Result: s.result}, nil
}

func (s *sender) provider() integrations.Provider {
	manifest, other := bareManifest("direct"), everyOperation{calls: &calls{}}
	manifest.Capabilities = []v1.Capability{
		v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_EMAIL_SEND, v1.Capability_CAPABILITY_WHATSAPP_SEND,
		v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_TELEGRAM_BOT,
	}
	return integrations.Provider{
		Manifest: manifest, SMS: s, Email: s, WhatsApp: s, MobilePush: s, Telegram: s, Callbacks: other, Connection: other, Settings: other,
	}
}

// uncheckedSender is an executor that looks at none of its answers.
type uncheckedSender struct {
	*sender
	nothingElse
}

// sends are the operations of the contract that answer with a SendResult, so that a new one joins the test.
func sends() []string {
	var names []string
	methods := v1.File_integration_v1_executor_proto.Services().ByName("ExecutorV6Service").Methods()
	for i := range methods.Len() {
		result := methods.Get(i).Output().Fields().ByName("result")
		if result != nil && result.Message() != nil && result.Message().FullName() == (&v1.SendResult{}).ProtoReflect().Descriptor().FullName() {
			names = append(names, string(methods.Get(i).Name()))
		}
	}
	return names
}

func TestTheAnswerToASendIsVouchedForOrAnError(t *testing.T) {
	const accepted, refused = v1.SendOutcome_SEND_OUTCOME_ACCEPTED, v1.SendOutcome_SEND_OUTCOME_REFUSED
	all := func(string) bool { return true }
	none := func(string) bool { return false }
	adapter := &sender{}
	executors := operationExecutors(t, adapter.provider())
	executors["unchecked server"] = served(t, uncheckedSender{adapter, nothingElse{executor.NewRegistry()}})
	if len(sends()) == 0 {
		t.Fatal("the contract has no send")
	}
	for name, tc := range map[string]struct {
		result *v1.SendResult
		id     string
		passes func(operation string) bool
	}{
		"no result":          {nil, "1", none},
		"no outcome":         {&v1.SendResult{Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED}, "1", none},
		"an unknown outcome": {&v1.SendResult{Outcome: 1000, Diagnostic: v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED}, "1", none},
		"accepted":           {&v1.SendResult{Outcome: accepted}, "1", all},
		"accepted without an id": {&v1.SendResult{Outcome: accepted}, "", func(operation string) bool {
			// A relay need not give an email an id, and an acknowledgement makes no message.
			return operation == "SendEmail" || operation == "AcknowledgeTelegram"
		}},
		"refused for a diagnostic":   {&v1.SendResult{Outcome: refused, Diagnostic: v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE}, "", all},
		"refused for a failure kind": {&v1.SendResult{Outcome: refused, FailureKind: v1.FailureKind_FAILURE_KIND_CONTENT, ErrorCode: 7}, "", all},
		"refused without a reason":   {&v1.SendResult{Outcome: refused, ErrorCode: 7}, "", none},
		"unconfirmed":                {&v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED}, "", all},
	} {
		adapter.result, adapter.id = tc.result, tc.id
		for mode, executor := range executors {
			for _, operation := range sends() {
				response, err := operationCalls[operation](t.Context(), executor, leastAccount(operation, 2))
				if !tc.passes(operation) {
					if err == nil || response.ProtoReflect().IsValid() {
						t.Errorf("%s, %s, %s: want an error, got %v, %v", mode, operation, name, response, err)
					}
					continue
				}
				if err != nil || !proto.Equal(response.(interface{ GetResult() *v1.SendResult }).GetResult(), tc.result) {
					t.Errorf("%s, %s, %s: got %v, %v", mode, operation, name, response, err)
				}
			}
		}
	}
}
