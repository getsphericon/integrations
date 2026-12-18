package meta

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type parameter struct {
	Type     string     `json:"type"`
	Text     string     `json:"text,omitempty"`
	Image    *mediaLink `json:"image,omitempty"`
	Video    *mediaLink `json:"video,omitempty"`
	Document *mediaLink `json:"document,omitempty"`
}

type mediaLink struct {
	Link string `json:"link"`
}

type component struct {
	Type       string      `json:"type"`
	SubType    string      `json:"sub_type,omitempty"`
	Index      string      `json:"index,omitempty"`
	Parameters []parameter `json:"parameters"`
}

type language struct {
	Code string `json:"code"`
}

type template struct {
	Name       string      `json:"name"`
	Language   language    `json:"language"`
	Components []component `json:"components,omitempty"`
}

type outbound struct {
	MessagingProduct string   `json:"messaging_product"`
	RecipientType    string   `json:"recipient_type"`
	To               string   `json:"to"`
	Type             string   `json:"type"`
	Template         template `json:"template"`
}

func components(t *v1.WhatsAppTemplate) []component {
	var out []component
	switch header := t.GetHeader().(type) {
	case *v1.WhatsAppTemplate_HeaderText:
		out = append(out, component{Type: "header", Parameters: []parameter{{Type: "text", Text: header.HeaderText}}})
	case *v1.WhatsAppTemplate_HeaderMedia:
		link := &mediaLink{Link: header.HeaderMedia.GetLink()}
		p := parameter{}
		switch header.HeaderMedia.GetKind() {
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE:
			p.Type, p.Image = "image", link
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO:
			p.Type, p.Video = "video", link
		default:
			p.Type, p.Document = "document", link
		}
		out = append(out, component{Type: "header", Parameters: []parameter{p}})
	}
	if len(t.GetBodyParameters()) > 0 {
		body := component{Type: "body"}
		for _, text := range t.GetBodyParameters() {
			body.Parameters = append(body.Parameters, parameter{Type: "text", Text: text})
		}
		out = append(out, body)
	}
	for _, button := range t.GetUrlButtons() {
		out = append(out, component{
			Type: "button", SubType: "url", Index: strconv.FormatUint(uint64(button.GetIndex()), 10),
			Parameters: []parameter{{Type: "text", Text: button.GetSuffix()}},
		})
	}
	return out
}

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
	payload, err := json.Marshal(outbound{
		MessagingProduct: "whatsapp", RecipientType: "individual", To: req.GetTo(), Type: "template",
		Template: template{Name: t.GetName(), Language: language{Code: t.GetLanguage()}, Components: components(t)},
	})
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
		if f, known := classify(code); hasCode && known {
			return refusal(f.diagnostic, f.kind, code), nil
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
