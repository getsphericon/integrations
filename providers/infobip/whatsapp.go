package infobip

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// templateBody holds the placeholders of a positional template, or the named parameters of a named
// one.
type templateBody struct {
	Type         string           `json:"type"`
	Placeholders []string         `json:"placeholders,omitzero"`
	Named        []namedParameter `json:"namedParameters,omitempty"`
}

type namedParameter struct {
	Name string `json:"parameterName"`
	Text string `json:"text"`
}

type templateHeader struct {
	Type        string `json:"type"`
	Name        string `json:"parameterName,omitempty"`
	Text        string `json:"text,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	MediaURL    string `json:"mediaUrl,omitempty"`
	Filename    string `json:"filename,omitempty"`
}

type templateButton struct {
	Type      string `json:"type"`
	Parameter string `json:"parameter"`
}

type templateData struct {
	Body    templateBody     `json:"body"`
	Header  *templateHeader  `json:"header,omitempty"`
	Buttons []templateButton `json:"buttons,omitempty"`
}

type templateContent struct {
	Name     string       `json:"templateName"`
	Language string       `json:"language"`
	Data     templateData `json:"templateData"`
}

type templateMessage struct {
	From    string          `json:"from"`
	To      string          `json:"to"`
	Content templateContent `json:"content"`
}

func dataOf(t *v1.WhatsAppTemplate) templateData {
	// Infobip requires the body, also of a template without placeholders.
	data := templateData{Body: bodyOf(t.GetBodyParameters())}
	switch header := t.GetHeader().(type) {
	case *v1.WhatsAppTemplate_HeaderText:
		if name := header.HeaderText.GetName(); name != "" {
			data.Header = &templateHeader{Type: "TEXT_NAMED_PARAMETERS", Name: name, Text: header.HeaderText.GetText()}
		} else {
			data.Header = &templateHeader{Type: "TEXT", Placeholder: header.HeaderText.GetText()}
		}
	case *v1.WhatsAppTemplate_HeaderMedia:
		data.Header = &templateHeader{MediaURL: header.HeaderMedia.GetLink()}
		switch header.HeaderMedia.GetKind() {
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE:
			data.Header.Type = "IMAGE"
		case v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO:
			data.Header.Type = "VIDEO"
		default:
			data.Header.Type, data.Header.Filename = "DOCUMENT", filename(header.HeaderMedia.GetLink())
		}
	}
	// Infobip's buttons carry no index: it takes them in the order the template registered them.
	buttons := slices.SortedStableFunc(slices.Values(t.GetUrlButtons()), func(a, b *v1.WhatsAppURLButton) int {
		return cmp.Compare(a.GetIndex(), b.GetIndex())
	})
	for _, button := range buttons {
		data.Buttons = append(data.Buttons, templateButton{Type: "URL", Parameter: button.GetSuffix()})
	}
	return data
}

// bodyOf reads parameters that all have names or none, which the executor checked.
func bodyOf(parameters []*v1.WhatsAppParameter) templateBody {
	if len(parameters) > 0 && parameters[0].GetName() != "" {
		body := templateBody{Type: "NAMED_PARAMETERS"}
		for _, p := range parameters {
			body.Named = append(body.Named, namedParameter{Name: p.GetName(), Text: p.GetText()})
		}
		return body
	}
	body := templateBody{Type: "POSITIONAL_PARAMETERS", Placeholders: []string{}}
	for _, p := range parameters {
		body.Placeholders = append(body.Placeholders, p.GetText())
	}
	return body
}

// filename names a document after its link, because Infobip requires a name and the request has none.
// https://api.infobip.com/platform/1/openapi/whatsapp (TemplateDocumentHeaderContent)
func filename(link string) string {
	if parsed, err := url.Parse(link); err == nil {
		if name := path.Base(parsed.Path); name != "." && name != "/" && utf8.RuneCountInString(name) <= 240 {
			return name
		}
	}
	return "document.pdf"
}

// SendWhatsApp sends one marketing template, on the endpoint of every template: Infobip routes a
// marketing one itself. https://www.infobip.com/docs/whatsapp/mm-lite
func (a *Adapter) SendWhatsApp(ctx context.Context, req *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	name, key := host(req.GetCredentials()["baseUrl"]), req.GetCredentials()["apiKey"]
	from := req.GetSettings()["from"]
	if name == "" || !validKey(key) || req.GetSettingsVersion() != 1 || !number.MatchString(from) {
		return refusedWhatsApp(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	t := req.GetTemplate()
	// Infobip's URL button takes a value and no name for it.
	if slices.ContainsFunc(t.GetUrlButtons(), func(b *v1.WhatsAppURLButton) bool { return b.GetParameterName() != "" }) {
		return refusedWhatsApp(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	payload, err := json.Marshal(map[string]any{"messages": []templateMessage{{
		From: strings.TrimPrefix(from, "+"), To: strings.TrimPrefix(req.GetTo(), "+"),
		Content: templateContent{Name: t.GetName(), Language: t.GetLanguage(), Data: dataOf(t)},
	}}})
	if err != nil {
		return refusedWhatsApp(v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	sent, err := a.send(ctx, name, key, "/whatsapp/1/message/template", payload)
	if err != nil {
		return nil, err
	}
	switch sent.outcome {
	case v1.SendOutcome_SEND_OUTCOME_ACCEPTED:
		return &v1.SendWhatsAppResponse{Outcome: sent.outcome, MessageId: sent.messageID}, nil
	case v1.SendOutcome_SEND_OUTCOME_REFUSED:
		out := refusedWhatsApp(whatsAppDiagnostic(sent.kind, sent.status.Name), sent.kind)
		out.ErrorCode = sent.status.ID
		return out, nil
	}
	return &v1.SendWhatsAppResponse{
		Outcome:    v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED,
		Diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}, nil
}

func refusedWhatsApp(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind}
}

func whatsAppDiagnostic(kind v1.FailureKind, statusName string) v1.Diagnostic {
	switch {
	case statusName == "REJECTED_FLOODING_FILTER":
		return v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED
	case kind == v1.FailureKind_FAILURE_KIND_DESTINATION:
		return v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE
	default:
		return diagnostic(kind)
	}
}

// whatsAppFailure classifies the error of a report, or its status when the error says nothing.
// EC_ACCOUNT_ISSUE and EC_PROVIDER_BILLING_ERROR are left out: Infobip does not say whether the
// account lacks money or a permission.
// https://www.infobip.com/docs/essentials/api-essentials/response-status-and-error-codes
func whatsAppFailure(errorName, statusName string) v1.FailureKind {
	switch errorName {
	case "EC_MARKETING_OPT_OUT":
		return v1.FailureKind_FAILURE_KIND_OPTED_OUT
	case "EC_FREQUENCY_CAPPING", "EC_SPAM_RATE", "EC_TOO_MANY_REQUESTS", "EC_MESSAGE_TYPE_EXHAUSTED":
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	case "EC_INVALID_TEMPLATE", "EC_TEMPLATE_NOT_SYNCED", "EC_TEMPLATE_NOT_AVAILABLE",
		"EC_INVALID_TEMPLATE_ARGS", "EC_BLOCKED_CONTENT":
		return v1.FailureKind_FAILURE_KIND_CONTENT
	// A person who blocked the business or one template has not asked to stop marketing.
	case "EC_TEMPLATE_BLOCKED_BY_USER", "EC_BLOCKED_USER", "EC_UNKNOWN_USER":
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case "EC_UNAUTHORIZED_ACCESS":
		return v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case "EC_FORBIDDEN_ACCESS", "EC_SENDER_NOT_REGISTERED", "EC_INVALID_WA_ACCOUNT_TYPE", "EC_SERVICE_NOT_ACTIVATED":
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	default:
		return statusFailure(statusName)
	}
}

// userID matches a business-scoped user id, which starts with a country code.
var userID = regexp.MustCompile(`^[A-Z]{2}\.[\x21-\x7e]{1,200}$`)

// phoneOf is the first of the values that is a phone number, in E.164, or empty.
func phoneOf(values ...string) string {
	for _, value := range values {
		if number.MatchString(value) {
			return "+" + strings.TrimPrefix(value, "+")
		}
	}
	return ""
}

func timeOf(value string) *timestamppb.Timestamp {
	at, err := time.Parse("2006-01-02T15:04:05Z0700", value)
	if err != nil {
		return nil
	}
	return timestamppb.New(at)
}

// whatsAppResult is one entry of a delivery report, which has a status, of a seen report, which has
// seenAt, or of an inbound message, which has a message.
type whatsAppResult struct {
	result
	SeenAt     string `json:"seenAt"`
	ReceivedAt string `json:"receivedAt"`
	Message    *struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Payload string `json:"payload"`
		Context struct {
			ID string `json:"id"`
		} `json:"context"`
	} `json:"message"`
	Contact struct {
		PhoneNumber string `json:"phoneNumber"`
		UserID      string `json:"userId"`
	} `json:"contact"`
}

// marketingNotice tells that a person stopped or resumed marketing messages. It is not in a results
// array and has no id. https://api.infobip.com/platform/1/openapi/whatsapp
type marketingNotice struct {
	From    string `json:"from"`
	Content *struct {
		From   string `json:"from"`
		Status string `json:"notificationMessagesStatus"`
	} `json:"content"`
	CreatedAt string `json:"createdAt"`
}

// whatsAppEvents reads a verified callback of a WhatsApp subscription. An event it does not know is
// verified and has no result.
func whatsAppEvents(raw []byte) *v1.VerifyCallbackResponse {
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	var body struct {
		Results []whatsAppResult `json:"results"`
		marketingNotice
	}
	if !utf8.Valid(raw) || json.Unmarshal(raw, &body) != nil {
		return malformed
	}

	events := &v1.WhatsAppEvents{}
	// One entry that cannot be used is skipped, so that it does not take the others with it.
	for _, entry := range body.Results {
		if !messageID.MatchString(entry.MessageID) {
			continue
		}
		switch {
		case entry.Status != nil:
			verdict, final := deliveryStatus(*entry.Status)
			if !final {
				continue
			}
			notice := &v1.DeliveryNotice{
				EventId: entry.MessageID + "/" + entry.Status.Name, MessageId: entry.MessageID, Status: verdict,
				Destination: phoneOf(entry.To, entry.Contact.PhoneNumber),
			}
			if verdict == v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED {
				notice.FailureKind = whatsAppFailure(entry.Error.Name, entry.Status.Name)
				if entry.Error.ID > 0 {
					notice.Code = strconv.Itoa(int(entry.Error.ID))
				}
			}
			events.Notices = append(events.Notices, notice)
		case entry.SeenAt != "":
			events.Notices = append(events.Notices, &v1.DeliveryNotice{
				EventId: entry.MessageID + "/SEEN", MessageId: entry.MessageID,
				Status:      v1.DeliveryStatus_DELIVERY_STATUS_READ,
				Destination: phoneOf(entry.From, entry.Contact.PhoneNumber),
			})
		case entry.Message != nil:
			update := &v1.WhatsAppUpdate{
				EventId: entry.MessageID, Phone: phoneOf(entry.From, entry.Contact.PhoneNumber),
				UserId: entry.Contact.UserID, OccurredAt: timeOf(entry.ReceivedAt),
			}
			switch entry.Message.Type {
			case "TEXT":
				update.Kind = &v1.WhatsAppUpdate_Text{Text: entry.Message.Text}
			case "BUTTON":
				update.Kind = &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{
					Payload: entry.Message.Payload, Text: entry.Message.Text, MessageId: entry.Message.Context.ID,
				}}
			default:
				continue
			}
			if update.Phone != "" || update.UserId != "" {
				events.Updates = append(events.Updates, update)
			}
		}
	}

	if content := body.Content; content != nil {
		var preference v1.WhatsAppMarketingPreference
		status := strings.ToLower(content.Status)
		switch status {
		case "stop":
			preference = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_STOP
		case "resume":
			preference = v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME
		}
		if preference != v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_UNSPECIFIED {
			update := &v1.WhatsAppUpdate{
				EventId: "marketing:" + body.From + ":" + content.From + ":" + status + ":" + body.CreatedAt,
				Phone:   phoneOf(content.From), OccurredAt: timeOf(body.CreatedAt),
				Kind: &v1.WhatsAppUpdate_Marketing{Marketing: preference},
			}
			if userID.MatchString(content.From) {
				update.UserId = content.From
			}
			// A stop that names nobody cannot be applied, and must not pass as read.
			if update.Phone == "" && update.UserId == "" {
				return malformed
			}
			events.Updates = append(events.Updates, update)
		}
	}

	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if len(events.Notices)+len(events.Updates) != 0 {
		response.Result = &v1.VerifyCallbackResponse_Whatsapp{Whatsapp: events}
	}
	return response
}
