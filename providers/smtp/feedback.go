package smtp

import (
	"context"
	_ "embed"
	"regexp"
	"strings"
	"sync"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/ses"
	"google.golang.org/protobuf/proto"
)

//go:embed mailgun.png
var mailgunLogo string

//go:embed postmark.png
var postmarkLogo string

const (
	MailgunID  = "mailgun"
	PostmarkID = "postmark"
)

func NewMailgun(conn Connection, allowPrivate bool) *Adapter {
	return &Adapter{providerID: MailgunID, connection: conn, allowPrivate: allowPrivate}
}

func NewPostmark(conn Connection, allowPrivate bool) *Adapter {
	return &Adapter{providerID: PostmarkID, connection: conn, allowPrivate: allowPrivate}
}

// feedbackAdapter is the Inbound adapter of a relay that reports on its own mail, with the headers
// its callbacks echo a message's origin from.
func feedbackAdapter(id string) *v1.InboundAdapter {
	feedback := feedbackProviders[id]
	return &v1.InboundAdapter{
		Name: id, SigningScheme: feedback.signing, SecretSchemaJson: feedback.schema,
		MessageIdHeaders: feedback.messageIDHeaders, OriginHeaders: feedback.originHeaders,
	}
}

var feedbackProviders = map[string]struct {
	name, instructions, schema, logo, signing string
	// messageIDHeaders and originHeaders are what the Provider's callbacks echo (InboundAdapter).
	messageIDHeaders, originHeaders []*v1.EchoHeader
}{
	MailgunID: {
		logo:          mailgunLogo,
		signing:       "hmac-sha256",
		originHeaders: []*v1.EchoHeader{{Name: "X-Mailgun-Variables", Value: `{"sphericon-origin":"{origin}"}`}},
		name:          "Mailgun",
		instructions:  "Send through Mailgun SMTP. Add the callback URL to the sending domain's delivered, failed and complained webhooks, and enter the webhook signing key. Reports cover deliveries, bounces, delays, drops and complaints.",
		schema:        `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["signingKey"],"properties":{"signingKey":{"type":"string","title":"Webhook signing key","writeOnly":true}}}`,
	},
	PostmarkID: {
		logo:    postmarkLogo,
		signing: "basic-auth",
		// Postmark assigns its own message id, so its webhook echoes the SMTP Message-ID from metadata.
		messageIDHeaders: []*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Message-Id", Value: "{message_id}"}},
		originHeaders:    []*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Origin", Value: "{origin}"}},
		name:             "Postmark",
		instructions:     "Send through Postmark SMTP. Add the callback URL to the message stream webhook with HTTP Basic authentication and enable Delivery, Bounce and Spam complaint. Reports cover deliveries, bounces, delays and complaints.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["user","password"],"properties":{"user":{"type":"string","title":"Webhook username"},"password":{"type":"string","title":"Webhook password","writeOnly":true}}}`,
	},
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if req.GetProviderId() != a.providerID {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if a.providerID == ID {
		return a.relayCallback(ctx, req)
	}
	switch a.providerID {
	case MailgunID:
		return verifyMailgun(req), nil
	case PostmarkID:
		return verifyPostmark(req), nil
	default:
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
}

func feedbackOutcome(outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: outcome}
}

func verifiedFeedback(notice *v1.DeliveryNotice) *v1.VerifyCallbackResponse {
	out := feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	if notice != nil {
		if notice.GetEventId() == "" {
			return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
		}
		notice.Destination = strings.ToLower(strings.TrimSpace(notice.Destination))
		reason := []rune(strings.TrimSpace(notice.GetEmail().GetReason()))
		notice.Email.Reason = string(reason[:min(len(reason), 500)])
		out.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: []*v1.DeliveryNotice{notice}}}
	}
	return out
}

var fromDomain = regexp.MustCompile(`@([a-z0-9.-]+)>?\s*$`)

func senderDomain(from string) string {
	if match := fromDomain.FindStringSubmatch(strings.ToLower(from)); match != nil {
		return match[1]
	}
	return ""
}

var sesCallbacks = sync.OnceValue(func() *ses.Adapter { return ses.New(nil) })

// relayCallbacks are the adapters a plain SMTP relay lists: the callbacks of the services that
// relay mail and report on it, read as those services' own adapters read them.
func (a *Adapter) relayCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	switch req.GetSettings()["adapter"] {
	case PostmarkID:
		return verifyPostmark(req), nil
	case MailgunID:
		return verifyMailgun(req), nil
	case "sns", "eventPublishing":
		delegated := proto.Clone(req).(*v1.VerifyCallbackRequest)
		delegated.ProviderId = ses.ID
		return sesCallbacks().VerifyCallback(ctx, delegated)
	default:
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
}

// relayAdapters are what the manifest of a plain SMTP relay lists.
func relayAdapters() []*v1.InboundAdapter {
	return []*v1.InboundAdapter{
		ses.SNSInboundAdapter(),
		ses.EventPublishingInboundAdapter(),
		feedbackAdapter(PostmarkID),
		feedbackAdapter(MailgunID),
	}
}
