package smtp

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	mailaddr "net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/wneessen/go-mail"
	smtpclient "github.com/wneessen/go-mail/smtp"
)

const ID = "smtp"

var mailPorts = []uint16{25, 465, 587, 2525}

// Adapter delivers prebuilt MIME. Allow private relays only under operator control.
type Adapter struct {
	providerID   string
	connection   Connection
	allowPrivate bool
}

// provider is the adapter with every operation it carries out.
func (a *Adapter) provider() integrations.Provider {
	return integrations.Provider{Manifest: a.Manifest(), Email: a, Callbacks: a, Connection: a}
}

func New(conn Connection, allowPrivate bool) integrations.Provider {
	return (&Adapter{providerID: ID, connection: conn, allowPrivate: allowPrivate}).provider()
}

func (a *Adapter) Manifest() *v1.ProviderManifest {
	feedbackID := `"x-feedback-id":"header",`
	if a.providerID == UnisenderGoID {
		// The relay drops headers outside its allowlist, including Feedback-ID.
		feedbackID = ""
	}
	manifest := &v1.ProviderManifest{
		ProviderId: a.providerID, DisplayName: "SMTP", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Maturity:             v1.Maturity_MATURITY_STABLE,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryEmail()},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		Description:          "Send email through an SMTP relay. SMTP alone reports no delivery, bounce or complaint feedback.",
		AccountSchemaJson:    a.accountSchema(),
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/" + a.providerID,
		UseSchemasJson:       map[string]string{"CAPABILITY_EMAIL_SEND": `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["from"],"x-identity":["from"],"x-sender-name":"fromName",` + feedbackID + `"properties":{"from":{"type":"string","title":"From address"},"fromName":{"type":"string","title":"From name"}}}`},
	}
	if a.providerID == ID {
		manifest.InboundAdapters = relayAdapters()
		manifest.RequestHeaders = relayRequestHeaders()
	}
	if feedback := feedbackProviders[a.providerID]; feedback.name != "" {
		manifest.DisplayName = feedback.name
		manifest.LogoPng = []byte(feedback.logo)
		manifest.Description = feedback.instructions
		manifest.Capabilities = append(manifest.Capabilities, v1.Capability_CAPABILITY_DELIVERY_CALLBACK)
		manifest.UseSchemasJson["CAPABILITY_DELIVERY_CALLBACK"] = feedback.schema
		// The Provider's callbacks are read by its one adapter, named as the Provider is. Its secret
		// fields are the delivery callback's.
		manifest.InboundAdapters = []*v1.InboundAdapter{feedbackAdapter(a.providerID)}
		manifest.RequestHeaders = slices.Clone(feedback.requestHeaders)
		manifest.SetupSections = feedback.setup
		if feedback.maturity != v1.Maturity_MATURITY_UNSPECIFIED {
			manifest.Maturity = feedback.maturity
		}
	}
	return manifest
}

// ValidPort checks the configured port before any network use.
func ValidPort(port int, allowPrivate bool) bool {
	return port > 0 && port <= 65535 && (allowPrivate || slices.Contains(mailPorts, uint16(port)))
}

func (a *Adapter) SendEmail(ctx context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.GetMime()) > integrations.MaxEmailMIMEBytes {
		return refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	credentials, ok := a.relay(req.GetAccount().GetProviderId(), req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if req.GetEnvelopeFrom() == "" || len(req.GetEnvelopeTo()) == 0 || len(req.GetMime()) == 0 {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	conn, closeConn, err := a.dial(ctx, credentials)
	if err != nil {
		return classify(err, v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION), nil
	}
	defer closeConn()

	// The executor carries bare addresses. The SMTP client writes paths verbatim.
	if err := conn.Mail((&mailaddr.Address{Address: req.GetEnvelopeFrom()}).String()); err != nil {
		return classify(err, v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION), nil
	}
	for _, recipient := range req.GetEnvelopeTo() {
		if err := conn.Rcpt((&mailaddr.Address{Address: recipient}).String()); err != nil {
			return classify(err, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED), nil
		}
	}
	data, err := conn.Data()
	if err != nil {
		return classify(err, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED), nil
	}
	mime := req.GetMime()
	// Unisender Go is told on every message what not to add.
	if a.providerID == UnisenderGoID {
		mime = withUnisenderGoSettings(mime)
	}
	if _, err := data.Write(mime); err != nil {
		return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED), nil
	}
	// The end marker can reach the relay while its answer is lost. A missing answer
	// at this point never authorizes another delivery attempt.
	err = data.Close()
	// The client takes 250 alone for success. By RFC 5321, sections 4.2.1 and 4.2.5, any 2yz takes the
	// message, 4yz and 5yz say that it was not taken, and no other reply says either.
	switch replyCode(conn, err) / 100 {
	case 2:
	case 4, 5:
		return classify(err, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED), nil
	default:
		return &v1.SendEmailResponse{Result: exchange.Unconfirmed(v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN)}, nil
	}
	accepted := &v1.SendEmailResponse{Result: exchange.Accepted()}
	// Resend replaces the Message-ID and names a message by its own id in its events, so the caller
	// is given that id. It is read for a plain SMTP account of Resend's relay too.
	if strings.EqualFold(credentials.host, Host(ResendID, nil)) {
		if reply, ok := data.(interface{ ServerResponse() string }); ok {
			accepted.MessageId = resendEmailID(reply.ServerResponse())
		}
	}
	_ = conn.Quit()
	return accepted, nil
}

// replyCode is the code of the reply to the end of a message, whose reading ended with err. It is zero
// without a whole reply.
func replyCode(conn *smtpclient.Client, err error) int {
	// textproto takes a last line that a lost connection cut off for a whole one, so its end is read again.
	if conn.Text.R.UnreadByte() != nil {
		return 0
	}
	if end, _ := conn.Text.R.ReadByte(); end != '\n' {
		return 0
	}
	if err == nil {
		return 250
	}
	if reply, ok := errors.AsType[*textproto.Error](err); ok {
		return reply.Code
	}
	return 0
}

type relayCredentials struct {
	host, username, password string
	port                     int
}

func (a *Adapter) relay(provider string, version uint32, credentials map[string]string) (relayCredentials, bool) {
	port, err := strconv.Atoi(credentials["port"])
	c := relayCredentials{
		host: Host(a.providerID, credentials), port: port,
		username: cmp.Or(fixedUsernames[a.providerID], credentials["username"]), password: credentials["password"],
	}
	return c, provider == a.providerID && version == 1 && c.host != "" &&
		err == nil && a.validPort(port)
}

func (a *Adapter) dial(ctx context.Context, credentials relayCredentials) (*smtpclient.Client, func(), error) {
	var dialer *net.Dialer
	if !a.allowPrivate {
		dialer = guardedDialer(a.connection.guard())
	}
	var stop func() bool
	opts := a.connection.options(credentials.host, credentials.port, dialer, func(conn net.Conn) {
		stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	})
	deadline, _ := ctx.Deadline()
	opts = append(opts, mail.WithTimeout(time.Until(deadline)))
	if credentials.username != "" || credentials.password != "" {
		// go-mail picks the strongest mechanism the relay offers and uses a plain-text one only over TLS.
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthAutoDiscover),
			mail.WithUsername(credentials.username), mail.WithPassword(credentials.password))
	}
	client, err := mail.NewClient(credentials.host, opts...)
	if err != nil {
		return nil, nil, err
	}
	conn, err := client.DialToSMTPClientWithContext(ctx)
	cleanup := func() {
		if stop != nil {
			stop()
		}
		if conn != nil {
			_ = conn.Close()
		}
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return conn, cleanup, nil
}
func refused(diagnostic v1.Diagnostic, kind v1.FailureKind) *v1.SendEmailResponse {
	return &v1.SendEmailResponse{Result: exchange.Refused(diagnostic, kind)}
}

// quotaReplies are the 5xx replies that report a spent sending quota, which comes back, and not a
// message the server will never take. Their enhanced codes have other meanings too, so the text decides.
var quotaReplies = []struct {
	code           int
	enhanced, text string
}{
	// https://knowledge.workspace.google.com/admin/support/troubleshooting/gmail-smtp-errors-and-codes
	{550, "5.4.5", "daily user sending limit exceeded"},
	{550, "5.4.5", "daily smtp relay limit exceeded"},
	// https://learn.microsoft.com/en-us/troubleshoot/exchange/send-emails/smtp-submission-improvements
	{554, "5.2.0", "submissionquotaexceededexception"},
	// https://learn.microsoft.com/en-us/defender-office-365/outbound-spam-sending-limits-troubleshoot
	{550, "5.7.233", "exceeded its daily limit for sending email to external recipients"},
}

func spentQuota(reply *textproto.Error) bool {
	enhanced, _, _ := strings.Cut(reply.Msg, " ")
	// A reply on several lines repeats the enhanced code on each, also in the middle of a sentence.
	var words []string
	for line := range strings.Lines(strings.ToLower(reply.Msg)) {
		words = append(words, strings.Fields(strings.TrimPrefix(line, enhanced))...)
	}
	text := strings.Join(words, " ")
	for _, quota := range quotaReplies {
		if reply.Code == quota.code && enhanced == quota.enhanced && strings.Contains(text, quota.text) {
			return true
		}
	}
	return false
}

func classify(err error, permanent v1.Diagnostic) *v1.SendEmailResponse {
	switch {
	case errors.Is(err, errNonPublic):
		return refused(v1.Diagnostic_DIAGNOSTIC_NON_PUBLIC_ADDRESS, v1.FailureKind_FAILURE_KIND_PERMISSION)
	case strings.Contains(err.Error(), "does not support STARTTLS"):
		return refused(v1.Diagnostic_DIAGNOSTIC_TLS_REQUIRED, v1.FailureKind_FAILURE_KIND_PERMISSION)
	case strings.HasSuffix(err.Error(), "server does not support SMTP AUTH"),
		errors.Is(err, mail.ErrNoSupportedAuthDiscovered), errors.Is(err, smtpclient.ErrUnencrypted):
		return refused(v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_CERTIFICATE, v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return refused(v1.Diagnostic_DIAGNOSTIC_INVALID_CERTIFICATE, v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if reply, ok := errors.AsType[*textproto.Error](err); ok {
		if spentQuota(reply) {
			return refused(v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA)
		}
		switch reply.Code {
		case 530, 534, 535, 538:
			return refused(v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
		case 552:
			if permanent == v1.Diagnostic_DIAGNOSTIC_RECIPIENT_REJECTED && strings.Contains(strings.ToLower(reply.Msg), "size") {
				return refused(v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE, v1.FailureKind_FAILURE_KIND_VALIDATION)
			}
		}
		switch reply.Code / 100 {
		case 5:
			return refused(permanent, v1.FailureKind_FAILURE_KIND_VALIDATION)
		case 4:
			text := strings.ToLower(reply.Msg)
			switch {
			case strings.Contains(text, "quota") && (strings.Contains(text, "daily") || strings.Contains(text, "24")):
				return refused(v1.Diagnostic_DIAGNOSTIC_QUOTA_EXCEEDED, v1.FailureKind_FAILURE_KIND_QUOTA)
			case strings.Contains(text, "sending rate"), strings.Contains(text, "rate limit"),
				strings.Contains(text, "throttl"), strings.Contains(text, "too many messages"),
				strings.Contains(text, "too fast"):
				return refused(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED)
			}
		}
	}
	return refused(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
}
