package meta

import (
	"context"
	"encoding/json"
	"net/http"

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
	endpoint := a.base + "/" + acct.phoneNumberID + "/messages"
	switch t.GetCategory() {
	case v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_MARKETING:
		endpoint = a.base + "/" + acct.phoneNumberID + "/marketing_messages"
	case v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY:
	default:
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	payload, err := whatsappcloud.Message(req.GetTo(), t, true)
	if err != nil {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	status, body, err := a.call(ctx, acct, http.MethodPost, endpoint, payload)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status == 0 {
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT), nil
	}
	switch {
	case status >= 200 && status < 300:
		var result struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		if err != nil || json.Unmarshal(body, &result) != nil || len(result.Messages) == 0 || result.Messages[0].ID == "" {
			return unconfirmed(v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE), nil
		}
		return &v1.SendWhatsAppResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: result.Messages[0].ID}, nil
	case status >= 400 && status < 500:
		code, hasCode := errorCode(body)
		if f, known := whatsappcloud.Classify(code); hasCode && known {
			return refusal(f.Diagnostic, f.Kind, code), nil
		}
		switch status {
		case http.StatusUnauthorized:
			return refusal(v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, code), nil
		case http.StatusForbidden:
			return refusal(v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION, code), nil
		case http.StatusTooManyRequests:
			return refusal(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, code), nil
		}
		return refusal(v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS, code), nil
	default:
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS), nil
	}
}
