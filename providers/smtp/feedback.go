package smtp

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"github.com/getsphericon/integrations"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/publichttp"
	"github.com/getsphericon/integrations/internal/sesfeedback"
	"github.com/getsphericon/integrations/internal/sns"
)

//go:embed mailgun.png
var mailgunLogo string

//go:embed postmark.png
var postmarkLogo string

//go:embed sendgrid.png
var sendgridLogo string

//go:embed resend.png
var resendLogo string

//go:embed brevo.png
var brevoLogo string

//go:embed mailjet.png
var mailjetLogo string

//go:embed smtp2go.png
var smtp2goLogo string

//go:embed socketlabs.png
var socketlabsLogo string

//go:embed unisendergo.png
var unisenderGoLogo string

const (
	MailgunID     = "mailgun"
	PostmarkID    = "postmark"
	SendGridID    = "sendgrid"
	ResendID      = "resend"
	BrevoID       = "brevo"
	MailjetID     = "mailjet"
	SMTP2GOID     = "smtp2go"
	SocketLabsID  = "socketlabs"
	UnisenderGoID = "unisender-go"
)

// originTag starts the value that names the origin of a message where a Provider echoes one string
// that other senders may set too.
const originTag = "sphericon-origin-"

func NewMailgun(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: MailgunID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewPostmark(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: PostmarkID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewSendGrid(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: SendGridID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewResend(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: ResendID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewBrevo(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: BrevoID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewMailjet(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: MailjetID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewSMTP2GO(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: SMTP2GOID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewSocketLabs(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: SocketLabsID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func NewUnisenderGo(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: UnisenderGoID, connection: conn, allowPrivate: allowPrivate}).provider()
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
	// requestHeaders are what its callbacks are verified by (ProviderManifest.request_headers).
	requestHeaders []string
	// messageIDHeaders and originHeaders are what the Provider's callbacks echo (InboundAdapter).
	messageIDHeaders, originHeaders []*v1.EchoHeader
	// maturity is stable when unspecified.
	maturity v1.Maturity
	// setup is the guidance a member follows in the Provider's console.
	setup []*v1.SetupSection
}{
	MailgunID: {
		logo:          mailgunLogo,
		signing:       "hmac-sha256",
		originHeaders: []*v1.EchoHeader{{Name: "X-Mailgun-Variables", Value: `{"sphericon-origin":"{origin}"}`}},
		name:          "Mailgun",
		instructions:  "Send through Mailgun SMTP. Add the callback URL to the sending domain's delivered, failed and complained webhooks, and enter the webhook signing key. Reports cover deliveries, bounces, delays, drops and complaints.",
		schema:        `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["signingKey"],"properties":{"signingKey":{"type":"string","title":"Webhook signing key","writeOnly":true}}}`,
	},
	SendGridID: {
		requestHeaders: []string{sendgridTimestampHeader, sendgridSignatureHeader},
		logo:           sendgridLogo,
		maturity:       v1.Maturity_MATURITY_BETA,
		signing:        "ecdsa-p256-sha256",
		// SendGrid's events carry the SMTP Message-ID as smtp-id, so only the origin needs a header.
		originHeaders: []*v1.EchoHeader{{Name: "X-SMTPAPI", Value: `{"unique_args":{"sphericon-origin":"{origin}"}}`}},
		name:          "SendGrid",
		instructions:  "Send email through Twilio SendGrid SMTP. Its signed Event Webhook reports deliveries, bounces, delays, drops and spam reports.",
		schema:        `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["verificationKey"],"properties":{"verificationKey":{"type":"string","title":"Verification key","description":"The public key SendGrid shows for the signed Event Webhook.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In SendGrid, open Settings, API Keys and create a key with the Mail Send permission. It is the SMTP password. The username is the same for every account, so it is not asked."},
			{Title: "Turn off SendGrid's tracking", Body: "Under Settings, Tracking, disable Open Tracking, Click Tracking and Subscription Tracking. Opens, clicks and unsubscribes are tracked for you, and SendGrid would rewrite the mail."},
			{Title: "Report deliveries", Body: "Under Settings, Mail Settings, Event Webhooks, create a webhook with the callback URL and select Delivered, Deferred, Dropped, Bounced and Spam Reports. Under Security features turn on the signed Event Webhook, save, open the webhook again and copy the verification key."},
		},
	},
	ResendID: {
		requestHeaders: resendScheme.RequestHeaders(),
		logo:           resendLogo,
		maturity:       v1.Maturity_MATURITY_BETA,
		signing:        "hmac-sha256",
		name:           "Resend",
		instructions:   "Send email through Resend SMTP. Its signed webhooks report deliveries, bounces, delays, drops and complaints.",
		schema:         `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["signingSecret"],"properties":{"signingSecret":{"type":"string","title":"Webhook signing secret","description":"The secret of the webhook in Resend. It starts with whsec_.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Create an API key", Body: "In Resend, verify your sending domain, then open API Keys and create a key that may send. It is the SMTP password. The username is the same for every account, so it is not asked."},
			{Title: "Keep Resend's tracking off", Body: "On the domain's page leave open and click tracking disabled, which is Resend's default. Opens and clicks are tracked for you."},
			{Title: "Report deliveries", Body: "Under Webhooks, add a webhook with the callback URL and select email.delivered, email.bounced, email.delivery_delayed, email.complained, email.suppressed and email.failed. Copy its signing secret."},
		},
	},
	BrevoID: {
		requestHeaders: []string{"Authorization"},
		logo:           brevoLogo,
		maturity:       v1.Maturity_MATURITY_BETA,
		signing:        "basic-auth",
		// Brevo's events carry X-Mailin-custom and the tags of X-Mailin-Tag back.
		messageIDHeaders: []*v1.EchoHeader{{Name: "X-Mailin-custom", Value: "{message_id}"}},
		originHeaders:    []*v1.EchoHeader{{Name: "X-Mailin-Tag", Value: originTag + "{origin}"}},
		name:             "Brevo",
		instructions:     "Send email through Brevo SMTP. Its webhooks report deliveries, bounces, delays, drops and complaints.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["user","password"],"properties":{"user":{"type":"string","title":"Webhook username","description":"A name you make up and enter on the webhook in Brevo."},"password":{"type":"string","title":"Webhook password","description":"A long random password you make up and enter on the webhook in Brevo.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Create an SMTP key", Body: "In Brevo, open SMTP & API, SMTP. Copy the Login and generate an SMTP key, which is not an API key. If Brevo blocks unknown IP addresses for SMTP keys, authorize the address your mail is sent from."},
			{Title: "Check Brevo's tracking", Body: "Brevo tracks opens and clicks of SMTP mail by default and rewrites its links. Ask Brevo support to turn this off for transactional email, since opens and clicks are tracked for you."},
			{Title: "Report deliveries", Body: "Under Integrations, Webhooks, add an outbound webhook for the callback URL. Choose basic authentication and enter a username and a password you make up; if your console does not offer it, write them into the URL, as in https://username:password@example.com/. Select the transactional email events Delivered, Soft bounce, Hard bounce, Invalid email, Deferred, Blocked, Error and Spam, and Complaint if it is listed apart."},
		},
	},
	MailjetID: {
		requestHeaders: []string{"Authorization"},
		logo:           mailjetLogo,
		maturity:       v1.Maturity_MATURITY_BETA,
		signing:        "basic-auth",
		// Mailjet names a message by its own id. Its events carry X-MJ-EventPayload and
		// X-MJ-CustomID back; the Message-ID goes into the former, as a CustomID holds 64 characters
		// (https://dev.mailjet.com/docs/email-api/send-api-v31/tag-email-messages).
		messageIDHeaders: []*v1.EchoHeader{{Name: "X-MJ-EventPayload", Value: "{message_id}"}},
		originHeaders:    []*v1.EchoHeader{{Name: "X-MJ-CustomID", Value: originTag + "{origin}"}},
		name:             "Mailjet",
		instructions:     "Send email through Mailjet SMTP. Its webhooks report deliveries, bounces, blocks and spam complaints.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["user","password"],"properties":{"user":{"type":"string","title":"Webhook username","description":"A name you make up and write into the webhook URL in Mailjet."},"password":{"type":"string","title":"Webhook password","description":"A long random password you make up and write into the webhook URL in Mailjet.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Get the SMTP credentials", Body: "In Mailjet, verify your sending domain or address, then open the SMTP settings of your account. The API key is the SMTP username and the secret key is the password."},
			{Title: "Turn off Mailjet's tracking", Body: "In your account settings, disable open tracking and click tracking. Opens and clicks are tracked for you, and Mailjet would rewrite the mail."},
			{Title: "Report deliveries", Body: "In your account's event tracking settings, set the callback URL for the Sent, Bounce, Blocked and Spam events, with a username and a password you make up written into it, as in https://username:password@example.com/. Turn on Group events to receive them in batches."},
		},
	},
	SMTP2GOID: {
		requestHeaders: []string{"Authorization"},
		logo:           smtp2goLogo,
		maturity:       v1.Maturity_MATURITY_BETA,
		signing:        "basic-auth",
		// SMTP2GO's events carry the SMTP Message-ID as message-id, so only the origin needs a
		// header, which a webhook echoes once it is listed there
		// (https://developers.smtp2go.com/reference/add-webhook).
		originHeaders: []*v1.EchoHeader{{Name: smtp2goOriginHeader, Value: "{origin}"}},
		name:          "SMTP2GO",
		instructions:  "Send email through SMTP2GO SMTP. Its webhooks report deliveries, bounces, rejections and spam complaints.",
		schema:        `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["user","password"],"properties":{"user":{"type":"string","title":"Webhook username","description":"A name you make up and enter on the webhook in SMTP2GO."},"password":{"type":"string","title":"Webhook password","description":"A long random password you make up and enter on the webhook in SMTP2GO.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Create an SMTP user", Body: "In SMTP2GO, verify your sender domain, then open Sending, SMTP Users and add a user. Its username and password are what you enter here."},
			{Title: "Turn off SMTP2GO's additions", Body: "On that SMTP user, keep open tracking, click tracking and the unsubscribe footer disabled. Opens, clicks and unsubscribes are tracked for you, and SMTP2GO would rewrite the mail."},
			{Title: "Report deliveries", Body: "Under Settings, Webhooks, add a webhook with the callback URL for that SMTP user. Set a basic authorization header with a username and a password you make up, or write them into the URL, as in https://username:password@example.com/. Set the output type to JSON, select the Delivered, Bounce, Spam and Reject events, and add " + smtp2goOriginHeader + " under Email headers."},
		},
	},
	SocketLabsID: {
		logo:     socketlabsLogo,
		maturity: v1.Maturity_MATURITY_BETA,
		signing:  "secret-token",
		// SocketLabs takes no Message-ID as its X-xsMessageId, and keeps a message's metadata pairs
		// together under 100 characters (https://help.socketlabs.com/docs/metadata-and-tags), which a
		// Message-ID can pass. A tag has no such bound and comes back in the events too.
		messageIDHeaders: []*v1.EchoHeader{{Name: "X-xsData", Value: `{"Tags":["` + socketlabsIDTag + `{message_id}"]}`}},
		originHeaders:    []*v1.EchoHeader{{Name: "X-xsMailingId", Value: originTag + "{origin}"}},
		name:             "SocketLabs",
		instructions:     "Send email through SocketLabs SMTP. Its event webhooks report deliveries, bounces, delays, drops and complaints.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["secretKey"],"properties":{"secretKey":{"type":"string","title":"Webhook secret key","description":"The Secret Key SocketLabs shows with the event webhook.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Get the SMTP credentials", Body: "In SocketLabs, select your server or subaccount and open Configuration, Key Manager. Under SMTP Credentials you find the server address, the username and the password."},
			{Title: "Turn off SocketLabs' tracking", Body: "Under Configuration, Advanced Authentication, in Engagement Tracking, turn off Automatic Tracking and Unsubscribe Tracking. Opens, clicks and unsubscribes are tracked for you."},
			{Title: "Report deliveries", Body: "Under Configuration, Event Webhooks, add a webhook with the callback URL and select the Delivered, Deferred, Failed and Complaint events. Enter its Secret Key here and save, then validate the webhook in SocketLabs."},
		},
	},
	UnisenderGoID: {
		logo:     unisenderGoLogo,
		maturity: v1.Maturity_MATURITY_BETA,
		signing:  "md5",
		// Unisender Go reads how to treat a message from one header, and drops the Message-ID
		// (https://godocs.unisender.ru/smtp-api). The origin's value takes the place of the
		// Message-ID's on a Test send, whose Message-ID nothing is matched by.
		messageIDHeaders: []*v1.EchoHeader{{Name: unisenderGoHeader, Value: unisenderGoOptions(map[string]string{unisenderGoMessageID: "{message_id}"})}},
		originHeaders:    []*v1.EchoHeader{{Name: unisenderGoHeader, Value: unisenderGoOptions(map[string]string{unisenderGoOrigin: "{origin}"})}},
		name:             "Unisender Go",
		instructions:     "Send email through Unisender Go SMTP. Its webhooks report deliveries, bounces, delays, drops and complaints. Its support has to allow switching off its unsubscribe footer and tracking, once, before anything is sent.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","description":"The API key the webhook is registered with: the user's or the project's. Unisender Go signs each callback with it.","writeOnly":true}}}`,
		setup: []*v1.SetupSection{
			{Title: "Get the SMTP credentials", Body: "In Unisender Go, verify your sending domain. The username is your user ID, or the ID of a project, and the password is the API key of that user or project."},
			{Title: "Ask support once, before you send anything", Body: "Write to Unisender Go support and ask, for that user or project, for the dynamic switching off of the unsubscribe link (the skip_unsubscribe parameter), not the forced one, and to allow track_links=0 and track_read=0. Support may ask you to sign a supplementary agreement. Send nothing through the relay until support has confirmed: until then transactional mail gets the unsubscribe footer and tracking too."},
			{Title: "Report deliveries", Body: "Register the callback URL with the Unisender Go API. Send a POST to https://goapi.unisender.ru/ru/transactional/api/v1/webhook/set.json with the headers Content-Type: application/json and X-API-KEY: your API key, and this body, with the callback URL as url:\n" +
				`{"url":"https://example.com/callback","status":"active","event_format":"json_post","delivery_info":1,"events":{"email_status":["delivered","soft_bounced","hard_bounced","spam"]}}` +
				"\nEnter the same API key here."},
		},
	},
	PostmarkID: {
		requestHeaders: []string{"Authorization"},
		logo:           postmarkLogo,
		signing:        "basic-auth",
		// Postmark assigns its own message id, so its webhook echoes the SMTP Message-ID from metadata.
		messageIDHeaders: []*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Message-Id", Value: "{message_id}"}},
		originHeaders:    []*v1.EchoHeader{{Name: "X-PM-Metadata-Sphericon-Origin", Value: "{origin}"}},
		name:             "Postmark",
		instructions:     "Send through Postmark SMTP. Add the callback URL to the message stream webhook with HTTP Basic authentication and enable Delivery, Bounce and Spam complaint. Reports cover deliveries, bounces, delays and complaints.",
		schema:           `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["user","password"],"properties":{"user":{"type":"string","title":"Webhook username"},"password":{"type":"string","title":"Webhook password","writeOnly":true}}}`,
	},
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if req.GetAccount().GetProviderId() != a.providerID {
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
	case SendGridID:
		return verifySendGrid(req), nil
	case ResendID:
		return verifyResend(req), nil
	case BrevoID:
		return verifyBrevo(req), nil
	case MailjetID:
		return verifyMailjet(req), nil
	case SMTP2GOID:
		return verifySMTP2GO(req), nil
	case SocketLabsID:
		return verifySocketLabs(req), nil
	case UnisenderGoID:
		return verifyUnisenderGo(req), nil
	default:
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
}

func feedbackOutcome(outcome v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: outcome}
}

// verifiedFeedback answers an authentic callback with the notices it carries; a nil one stands for
// an event with nothing to report.
func verifiedFeedback(notices ...*v1.DeliveryNotice) *v1.VerifyCallbackResponse {
	out := feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	var reported []*v1.DeliveryNotice
	for _, notice := range notices {
		if notice == nil {
			continue
		}
		if notice.GetEventId() == "" {
			return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
		}
		notice.Destination = strings.ToLower(strings.TrimSpace(notice.Destination))
		reason := []rune(strings.TrimSpace(notice.GetEmail().GetReason()))
		notice.Email.Reason = string(reason[:min(len(reason), 500)])
		reported = append(reported, notice)
	}
	if len(reported) > 0 {
		out.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: reported}}
	}
	return out
}

// batchFeedback answers a callback of several events, each read by itself, so that one that cannot
// be read does not hold back the others. The callback is unreadable only when none can be.
func batchFeedback(events []json.RawMessage, read func(json.RawMessage) (*v1.DeliveryNotice, bool)) *v1.VerifyCallbackResponse {
	notices := make([]*v1.DeliveryNotice, 0, len(events))
	for _, event := range events {
		if notice, ok := read(event); ok {
			notices = append(notices, notice)
		}
	}
	if len(events) > 0 && len(notices) == 0 {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	return verifiedFeedback(notices...)
}

// oneOrMany splits a body that holds one event, or an array of them.
func oneOrMany(body []byte) ([]json.RawMessage, error) {
	var event json.RawMessage
	if err := json.Unmarshal(body, &event); err != nil {
		return nil, err
	}
	var events []json.RawMessage
	// A null is no list.
	if json.Unmarshal(event, &events) != nil || events == nil {
		return []json.RawMessage{event}, nil
	}
	return events, nil
}

// eventName reads which event of a batch one is, before anything else of it is read.
func eventName(event json.RawMessage) (string, bool) {
	var named struct {
		Event string `json:"event"`
	}
	err := json.Unmarshal(event, &named)
	return named.Event, err == nil && named.Event != ""
}

// addressed reports whether a notice has what its caller cannot do without.
func addressed(notice *v1.DeliveryNotice) bool {
	return notice.GetEventId() != "" && strings.Contains(notice.GetDestination(), "@")
}

// verifyBasicAuth holds a callback to the username and password set on its webhook.
func verifyBasicAuth(req *v1.VerifyCallbackRequest) bool {
	header := make(http.Header)
	if value := callbackHeader(req, "Authorization"); value != "" {
		header.Set("Authorization", value)
	}
	user, pass, ok := (&http.Request{Header: header}).BasicAuth()
	credentials := req.GetAccount().GetCredentials().GetValues()
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(credentials["user"]))
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(credentials["password"])) |
		subtle.ConstantTimeCompare([]byte(pass), []byte(credentials["previousPassword"]))
	return ok && user != "" && pass != "" && userOK&passOK == 1
}

// callbackHeader returns the one value of a header, or nothing when it is absent or repeated.
func callbackHeader(req *v1.VerifyCallbackRequest, name string) string {
	var values [][]byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), name) {
			values = append(values, header.GetValues()...)
		}
	}
	if len(values) != 1 {
		return ""
	}
	return string(values[0])
}

// fresh reports whether a signed Unix time in seconds is within the bounds around now.
func fresh(timestamp string, maxAge, maxAhead time.Duration) bool {
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	age := time.Since(time.Unix(seconds, 0))
	return age <= maxAge && age >= -maxAhead
}

// bracketedID writes a Message-ID as a message header does, which is how the caller holds it.
func bracketedID(id string) string {
	if id = strings.Trim(strings.TrimSpace(id), "<>"); id != "" {
		return "<" + id + ">"
	}
	return ""
}

var fromDomain = regexp.MustCompile(`@([a-z0-9.-]+)>?\s*$`)

func senderDomain(from string) string {
	if match := fromDomain.FindStringSubmatch(strings.ToLower(from)); match != nil {
		return match[1]
	}
	return ""
}

var sesFeedback = sync.OnceValue(func() *sesfeedback.Reader {
	return sesfeedback.New(sns.NewVerifier(publichttp.WithoutRedirects(publichttp.NewClient())))
})

// relayCallbacks are the adapters a plain SMTP relay lists: the callbacks of the services that
// relay mail and report on it, read as those services' own adapters read them.
func (a *Adapter) relayCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	switch req.GetSettings()["adapter"] {
	case PostmarkID:
		return verifyPostmark(req), nil
	case MailgunID:
		return verifyMailgun(req), nil
	case SendGridID:
		return verifySendGrid(req), nil
	case ResendID:
		return verifyResend(req), nil
	case BrevoID:
		return verifyBrevo(req), nil
	case MailjetID:
		return verifyMailjet(req), nil
	case SMTP2GOID:
		return verifySMTP2GO(req), nil
	case SocketLabsID:
		return verifySocketLabs(req), nil
	case UnisenderGoID:
		return verifyUnisenderGo(req), nil
	case "sns", "eventPublishing":
		return sesFeedback().VerifyCallback(ctx, req)
	default:
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
}

// relayRequestHeaders is what any of those adapters reads, as a plain relay's sender can be read by each.
func relayRequestHeaders() []string {
	headers := sesfeedback.RequestHeaders()
	for _, adapter := range relayAdapters() {
		headers = append(headers, feedbackProviders[adapter.GetName()].requestHeaders...)
	}
	slices.Sort(headers)
	return slices.Compact(headers)
}

// relayAdapters are what the manifest of a plain SMTP relay lists.
func relayAdapters() []*v1.InboundAdapter {
	return append(sesfeedback.InboundAdapters(),
		feedbackAdapter(PostmarkID),
		feedbackAdapter(MailgunID),
		feedbackAdapter(SendGridID),
		feedbackAdapter(ResendID),
		feedbackAdapter(BrevoID),
		feedbackAdapter(MailjetID),
		feedbackAdapter(SMTP2GOID),
		feedbackAdapter(SocketLabsID),
		feedbackAdapter(UnisenderGoID),
	)
}
