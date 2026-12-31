package dialog360

import (
	"context"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
)

func refusal(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Result: exchange.Refused(diagnostic, kind)}
}

// SendWhatsApp sends one marketing template to the Marketing Messages API.
func (a *Adapter) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	acct, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok || req.GetAccount().GetSettingsVersion() != 1 {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	// 360dialog's examples write a recipient as digits, without the plus.
	// https://docs.360dialog.com/docs/resources/phone-numbers/usernames-and-bsuid
	payload, err := whatsappcloud.Message(strings.TrimPrefix(req.GetTo(), "+"), req.GetTemplate())
	if err != nil {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	// message_status is not read. A message held for template pacing has its id and is sent later, or
	// fails in a webhook with 132015 or 135000. "paused" is only listed in the schema, and it too comes
	// with an id, so neither is a definite refusal.
	// https://docs.360dialog.com/docs/resources/templates/sending-template-messages
	var accepted struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	answer, err := a.call(ctx, acct.key, http.MethodPost, "marketing_messages", payload, &accepted)
	if err != nil {
		return nil, err
	}
	if answer.Issue == nil && len(accepted.Messages) > 0 && accepted.Messages[0].ID != "" {
		return &v1.SendWhatsAppResponse{Result: exchange.Accepted(), MessageId: accepted.Messages[0].ID}, nil
	}
	result := answer.Failure()
	if answer.Refused() {
		refused, code := refusalOf(answer.Status, answer.Body)
		result.Diagnostic, result.FailureKind, result.ErrorCode = refused.Diagnostic, refused.Kind, int32(code)
	}
	return &v1.SendWhatsAppResponse{Result: result}, nil
}
