package dialog360

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
)

func refusal(diagnostic v1.Diagnostic, kind v1.FailureKind, code int) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{
		Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: int32(code),
	}
}

func unconfirmed(diagnostic v1.Diagnostic) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{
		Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: diagnostic, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}
}

// SendWhatsApp sends one template. Marketing templates go to the Marketing Messages API.
func (a *Adapter) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	acct, ok := accountOf(req.GetCredentials())
	if !ok || req.GetSettingsVersion() != 1 {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	t := req.GetTemplate()
	path := "messages"
	switch t.GetCategory() {
	case v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_MARKETING:
		path = "marketing_messages"
	case v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY:
	default:
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	// 360dialog's examples write a recipient as digits, without the plus.
	// https://docs.360dialog.com/docs/resources/phone-numbers/usernames-and-bsuid
	payload, err := whatsappcloud.Message(strings.TrimPrefix(req.GetTo(), "+"), t, false)
	if err != nil {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	status, body, err := a.call(ctx, acct.key, http.MethodPost, path, payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch {
	case status == 0:
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT), nil
	case status >= 200 && status < 300:
		// message_status is not read. A message held for template pacing has its id and is sent
		// later, or fails in a webhook with 132015 or 135000. "paused" is only listed in the schema,
		// and it too comes with an id, so neither is a definite refusal.
		// https://docs.360dialog.com/docs/resources/templates/sending-template-messages
		var result struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		if err != nil || json.Unmarshal(body, &result) != nil || len(result.Messages) == 0 || result.Messages[0].ID == "" {
			return unconfirmed(v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE), nil
		}
		return &v1.SendWhatsAppResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: result.Messages[0].ID}, nil
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout:
		f, code := refusalOf(status, body)
		return refusal(f.Diagnostic, f.Kind, code), nil
	default:
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS), nil
	}
}
