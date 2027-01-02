// Package whatsappcloud holds what the adapters of Meta's WhatsApp Cloud API and of the services that
// pass it through share: the webhook envelope, the error codes and the body of a passed-through
// template message.
package whatsappcloud

import (
	"encoding/json"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
)

type parameter struct {
	Type          string     `json:"type"`
	ParameterName string     `json:"parameter_name,omitempty"`
	Text          string     `json:"text,omitempty"`
	Image         *mediaLink `json:"image,omitempty"`
	Video         *mediaLink `json:"video,omitempty"`
	Document      *mediaLink `json:"document,omitempty"`
}

type mediaLink struct {
	Link string `json:"link"`
}

type component struct {
	Type       string      `json:"type"`
	SubType    string      `json:"sub_type,omitempty"`
	Index      *uint32     `json:"index,omitempty"`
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

func textParameter(name, text string) parameter {
	return parameter{Type: "text", ParameterName: name, Text: text}
}

func components(t *v1.WhatsAppTemplate) []component {
	var out []component
	switch header := t.GetHeader().(type) {
	case *v1.WhatsAppTemplate_HeaderText:
		out = append(out, component{Type: "header", Parameters: []parameter{textParameter(header.HeaderText.GetName(), header.HeaderText.GetText())}})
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
		out = append(out, component{Type: "body", Parameters: lo.Map(t.GetBodyParameters(), func(p *v1.WhatsAppParameter, _ int) parameter {
			return textParameter(p.GetName(), p.GetText())
		})})
	}
	for _, button := range t.GetUrlButtons() {
		out = append(out, component{
			Type: "button", SubType: "url", Index: new(button.GetIndex()),
			Parameters: []parameter{textParameter(button.GetParameterName(), button.GetSuffix())},
		})
	}
	return out
}

// Message is the body that sends the template to the recipient through a service that passes it on to
// Meta.
func Message(to string, t *v1.WhatsAppTemplate) ([]byte, error) {
	return json.Marshal(outbound{
		MessagingProduct: "whatsapp", RecipientType: "individual", To: to, Type: "template",
		Template: template{Name: t.GetName(), Language: language{Code: t.GetLanguage()}, Components: components(t)},
	})
}
