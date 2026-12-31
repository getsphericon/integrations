package integrations

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// SMSExecutor sends one SMS. An execution error leaves acceptance unknown. The caller must not retry that message.
type SMSExecutor interface {
	SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error)
}

// MaxEmailMIMEBytes leaves room for the envelope and credentials within gRPC's
// default 4 MiB receive limit. The same bound applies to embedded execution.
const MaxEmailMIMEBytes = 3 << 20

// EmailExecutor delivers a caller-built MIME message. An execution error leaves
// acceptance unknown. Callers must not replay such a request.
type EmailExecutor interface {
	SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error)
}

// WhatsAppExecutor sends one approved WhatsApp marketing template. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type WhatsAppExecutor interface {
	SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error)
}

// WhatsAppTemplateLister reads every template of the Messaging account behind a sender. It changes
// nothing, so a call that failed can be made again.
type WhatsAppTemplateLister interface {
	ListWhatsAppTemplates(context.Context, *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error)
}

// MobilePushExecutor sends one notification to a person's apps through a push service. An execution
// error leaves acceptance unknown. Callers must not replay such a request.
type MobilePushExecutor interface {
	SendMobilePush(context.Context, *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error)
}

// TelegramExecutor sends messages and acknowledges incoming button queries for the Telegram Channel.
type TelegramExecutor interface {
	SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error)
	AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error)
}
