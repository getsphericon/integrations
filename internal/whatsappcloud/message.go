// Package whatsappcloud holds what Meta's WhatsApp Cloud API and the services that pass it through
// share: the body of a template message, the webhook envelope and the error codes.
package whatsappcloud

import (
	"encoding/json"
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
	Type       string          `json:"type"`
	SubType    string          `json:"sub_type,omitempty"`
	Index      json.RawMessage `json:"index,omitempty"`
	Parameters []parameter     `json:"parameters"`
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

func components(t *v1.WhatsAppTemplate, quotedIndex bool) []component {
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
		index := strconv.FormatUint(uint64(button.GetIndex()), 10)
		if quotedIndex {
			index = `"` + index + `"`
		}
		out = append(out, component{
			Type: "button", SubType: "url", Index: json.RawMessage(index),
			Parameters: []parameter{{Type: "text", Text: button.GetSuffix()}},
		})
	}
	return out
}

// Message is the body that sends the template to the recipient. quotedIndex writes the index of a
// button as a string, which Meta takes; the schemas of other services type it as an integer.
func Message(to string, t *v1.WhatsAppTemplate, quotedIndex bool) ([]byte, error) {
	return json.Marshal(outbound{
		MessagingProduct: "whatsapp", RecipientType: "individual", To: to, Type: "template",
		Template: template{Name: t.GetName(), Language: language{Code: t.GetLanguage()}, Components: components(t, quotedIndex)},
	})
}
