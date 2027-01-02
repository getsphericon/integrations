package meta

import (
	"context"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/sphericon/libs/whatsapp"
	"github.com/samber/lo"
)

// ListWhatsAppTemplates reads the templates of the sender's WhatsApp Business account. The client
// reads Meta's pages to the end or fails.
func (a *Adapter) ListWhatsAppTemplates(ctx context.Context, req *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	token := req.GetAccount().GetCredentials().GetValues()["accessToken"]
	from, ok := senderOf(req.GetSettings())
	if token == "" {
		return &v1.ListWhatsAppTemplatesResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if !ok || req.GetAccount().GetSettingsVersion() != settingsVersion {
		return &v1.ListWhatsAppTemplatesResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	templates, err := a.client.Templates(ctx, token, from.messagingAccountID)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return listFailure(err), nil
	}
	definitions := lo.Map(templates, func(template whatsapp.Template, _ int) *v1.WhatsAppTemplateDefinition {
		return definitionOf(template)
	})
	return &v1.ListWhatsAppTemplatesResponse{Templates: definitions}, nil
}

// invalidParameter is Meta's code for a request it cannot use, such as one of an unknown id.
const invalidParameter = 100

func listFailure(err error) *v1.ListWhatsAppTemplatesResponse {
	issue := issueOf(err)
	if issue.GetErrorCode() == invalidParameter && issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
		issue.Kind = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	}
	return &v1.ListWhatsAppTemplatesResponse{Issue: issue}
}

var mediaKinds = map[whatsapp.HeaderFormat]v1.WhatsAppMediaKind{
	whatsapp.HeaderImage:    v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE,
	whatsapp.HeaderVideo:    v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO,
	whatsapp.HeaderDocument: v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT,
}

var buttonKinds = map[whatsapp.ButtonType]v1.WhatsAppButtonKind{
	whatsapp.ButtonURL:         v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL,
	whatsapp.ButtonPhoneNumber: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_PHONE_NUMBER,
	whatsapp.ButtonQuickReply:  v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_QUICK_REPLY,
	whatsapp.ButtonCopyCode:    v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_COPY_CODE,
}

func variablesOf(text string) []*v1.WhatsAppTemplateVariable {
	return lo.Map(whatsapp.Variables(text), func(placeholder string, _ int) *v1.WhatsAppTemplateVariable {
		variable := &v1.WhatsAppTemplateVariable{Placeholder: placeholder}
		// Meta's named parameters start with a letter, so a number is a positional one.
		if strings.Trim(placeholder, "0123456789") != "" {
			variable.ParameterName = placeholder
		}
		return variable
	})
}

// definitionOf describes a template and says whether the send request can fill all it needs. What
// is not known to be fillable is not: a new part of Meta's may need a value.
func definitionOf(t whatsapp.Template) *v1.WhatsAppTemplateDefinition {
	out := &v1.WhatsAppTemplateDefinition{
		Name: t.Name, Language: t.Language, Category: string(t.Category), Status: string(t.Status), Fillable: true,
	}
	switch t.ParameterFormat {
	// Meta's default.
	case "", whatsapp.ParameterFormatPositional:
		out.ParameterFormat = v1.WhatsAppParameterFormat_WHATS_APP_PARAMETER_FORMAT_POSITIONAL
	case whatsapp.ParameterFormatNamed:
		out.ParameterFormat = v1.WhatsAppParameterFormat_WHATS_APP_PARAMETER_FORMAT_NAMED
	default:
		out.Fillable = false
	}
	for _, component := range t.Components {
		switch component.Type {
		case whatsapp.ComponentHeader:
			header := &v1.WhatsAppTemplateHeader{MediaKind: mediaKinds[component.Format]}
			if component.Format == whatsapp.HeaderText {
				header.Text, header.Variables = component.Text, variablesOf(component.Text)
				out.Fillable = out.Fillable && len(header.Variables) <= 1
			} else {
				out.Fillable = out.Fillable && header.MediaKind != v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_UNSPECIFIED
			}
			out.Header = header
		case whatsapp.ComponentBody:
			out.Body = &v1.WhatsAppTemplateBody{Text: component.Text, Variables: variablesOf(component.Text)}
		case whatsapp.ComponentFooter:
			out.Footer = component.Text
		case whatsapp.ComponentButtons:
			for index, button := range component.Buttons {
				described := &v1.WhatsAppTemplateButton{
					Index: uint32(index), Kind: buttonKinds[button.Type], Text: button.Text,
					Url: button.URL, PhoneNumber: button.PhoneNumber,
				}
				switch button.Type {
				case whatsapp.ButtonURL:
					described.Variables = variablesOf(button.URL)
					out.Fillable = out.Fillable && len(described.Variables) <= 1
				case whatsapp.ButtonPhoneNumber, whatsapp.ButtonQuickReply:
				default:
					out.Fillable = false
				}
				out.Buttons = append(out.Buttons, described)
			}
		default:
			out.Fillable = false
		}
	}
	return out
}
