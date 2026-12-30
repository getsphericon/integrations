package meta

import (
	"context"
	"errors"
	"net/http"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/whatsappcloud"
	"github.com/getsphericon/sphericon/libs/whatsapp"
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

func parameterOf(p *v1.WhatsAppParameter) whatsapp.Parameter {
	return whatsapp.Parameter{Name: p.GetName(), Text: p.GetText()}
}

func templateMessage(to string, t *v1.WhatsAppTemplate) whatsapp.TemplateMessage {
	message := whatsapp.TemplateMessage{To: to, Name: t.GetName(), Language: t.GetLanguage()}
	switch header := t.GetHeader().(type) {
	case *v1.WhatsAppTemplate_HeaderText:
		message.HeaderText = new(parameterOf(header.HeaderText))
	case *v1.WhatsAppTemplate_HeaderMedia:
		media := &whatsapp.Media{Link: header.HeaderMedia.GetLink()}
		switch header.HeaderMedia.GetKind() {
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE:
			media.Kind = whatsapp.MediaImage
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO:
			media.Kind = whatsapp.MediaVideo
		default:
			media.Kind = whatsapp.MediaDocument
		}
		message.HeaderMedia = media
	}
	for _, p := range t.GetBodyParameters() {
		message.Body = append(message.Body, parameterOf(p))
	}
	for _, button := range t.GetUrlButtons() {
		message.URLButtons = append(message.URLButtons, whatsapp.URLButton{
			Index: int(button.GetIndex()), Suffix: whatsapp.Parameter{Name: button.GetParameterName(), Text: button.GetSuffix()},
		})
	}
	return message
}

// SendWhatsApp sends one marketing template on the Marketing Messages API.
func (a *Adapter) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	token := req.GetAccount().GetCredentials().GetValues()["accessToken"]
	from, ok := senderOf(req.GetSettings())
	if !ok || token == "" || req.GetAccount().GetSettingsVersion() != settingsVersion {
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), nil
	}
	traced, unsent := exchange.Trace(ctx)
	sent, err := a.client.SendTemplate(traced, token, from.phoneNumberID, templateMessage(req.GetTo(), req.GetTemplate()))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if unsent() {
			return refusal(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 0), nil
		}
		return sendFailure(err), nil
	}
	return &v1.SendWhatsAppResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED, MessageId: sent.ID}, nil
}

// sendFailure reads the client's error. Only Meta's own answer with a refusing status is a definite refusal.
// Meta's words stay out of the response: they can quote the message or the recipient.
func sendFailure(err error) *v1.SendWhatsAppResponse {
	var refused *whatsapp.APIError
	var unusable *whatsapp.ResponseError
	var lost *whatsapp.TransportError
	switch {
	case errors.As(err, &refused):
		if !exchange.Refuses(refused.Status) {
			return unconfirmed(v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS)
		}
		failure, known := whatsappcloud.Classify(refused.Code)
		if !known {
			return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT, refused.Code)
		}
		return refusal(failure.Diagnostic, failure.Kind, refused.Code)
	case errors.As(err, &unusable):
		// A proxy can throttle with a body of its own, and a 429 takes no message.
		if unusable.Status == http.StatusTooManyRequests {
			return refusal(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 0)
		}
		if unusable.Status >= 200 && unusable.Status < 300 {
			return unconfirmed(v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE)
		}
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS)
	case errors.As(err, &lost):
		return unconfirmed(v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT)
	default:
		// The client refused the message before sending it.
		return refusal(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION, 0)
	}
}
