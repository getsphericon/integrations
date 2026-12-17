package smtp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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

func New(conn Connection, allowPrivate bool) *Adapter {
	return &Adapter{providerID: ID, connection: conn, allowPrivate: allowPrivate}
}

func (a *Adapter) Manifest() *v1.ProviderManifest {
	manifest := &v1.ProviderManifest{
		ProviderId: a.providerID, DisplayName: "SMTP", SettingsVersion: 1,
		Maturity:             v1.Maturity_MATURITY_STABLE,
		Categories:           []v1.Category{v1.Category_CATEGORY_MESSAGING, v1.Category_CATEGORY_EMAIL},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		Description:          "Send email through an SMTP relay. SMTP alone reports no delivery, bounce or complaint feedback.",
		AccountSchemaJson:    `{"type":"object","required":["host","port"],"x-identity":["host","port","username"],"properties":{"host":{"type":"string","title":"SMTP host"},"port":{"type":"string","title":"SMTP port","enum":["25","465","587","2525"]},"username":{"type":"string","title":"Username"},"password":{"type":"string","title":"Password","writeOnly":true}}}`,
		UseSchemasJson:       map[string]string{"CAPABILITY_EMAIL_SEND": `{"type":"object","required":["from"],"properties":{"from":{"type":"string","title":"From address"},"fromName":{"type":"string","title":"From name"}}}`},
	}
	if a.allowPrivate || a.connection.Public != nil {
		manifest.AccountSchemaJson = strings.Replace(manifest.AccountSchemaJson,
			`"enum":["25","465","587","2525"]`, `"pattern":"^[1-9][0-9]{0,4}$"`, 1)
	}
	if feedback := feedbackProviders[a.providerID]; feedback.name != "" {
		manifest.DisplayName = feedback.name
		manifest.LogoPng = []byte(feedback.logo)
		manifest.Description = feedback.instructions
		manifest.Capabilities = append(manifest.Capabilities, v1.Capability_CAPABILITY_DELIVERY_CALLBACK)
		manifest.UseSchemasJson["CAPABILITY_DELIVERY_CALLBACK"] = feedback.schema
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
		return refused("message_too_large", v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	credentials, ok := a.relay(req.GetProviderId(), req.GetSettingsVersion(), req.GetCredentials())
	if !ok {
		return refused("invalid_settings", v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	if req.GetEnvelopeFrom() == "" || len(req.GetEnvelopeTo()) == 0 || len(req.GetMime()) == 0 {
		return refused("invalid_request", v1.FailureKind_FAILURE_KIND_VALIDATION), nil
	}
	conn, closeConn, err := a.dial(ctx, credentials)
	if err != nil {
		return classify(err, "sender_configuration"), nil
	}
	defer closeConn()

	if err := conn.Mail(req.GetEnvelopeFrom()); err != nil {
		return classify(err, "sender_configuration"), nil
	}
	for _, recipient := range req.GetEnvelopeTo() {
		if err := conn.Rcpt(recipient); err != nil {
			return classify(err, "recipient_rejected"), nil
		}
	}
	data, err := conn.Data()
	if err != nil {
		return classify(err, "recipient_rejected"), nil
	}
	if _, err := data.Write(req.GetMime()); err != nil {
		return refused("transport_failure", v1.FailureKind_FAILURE_KIND_UNSPECIFIED), nil
	}
	// The end marker can reach the relay while its answer is lost. A missing answer
	// at this point never authorizes another delivery attempt.
	if err := data.Close(); err != nil {
		if _, isReply := errors.AsType[*textproto.Error](err); !isReply {
			return &v1.SendEmailResponse{
				Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Code: "acceptance_unknown",
				FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
			}, nil
		}
		return classify(err, "recipient_rejected"), nil
	}
	_ = conn.Quit()
	return &v1.SendEmailResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, nil
}

type relayCredentials struct {
	host, username, password string
	port                     int
}

func (a *Adapter) relay(provider string, version uint32, credentials map[string]string) (relayCredentials, bool) {
	port, err := strconv.Atoi(credentials["port"])
	c := relayCredentials{host: credentials["host"], port: port, username: credentials["username"], password: credentials["password"]}
	return c, provider == a.providerID && version == 1 && c.host != "" &&
		err == nil && ValidPort(port, a.allowPrivate || a.connection.Public != nil)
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
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthPlain),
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
func refused(code string, kind v1.FailureKind) *v1.SendEmailResponse {
	return &v1.SendEmailResponse{Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Code: code, FailureKind: kind}
}

func classify(err error, permanent string) *v1.SendEmailResponse {
	switch {
	case errors.Is(err, errNonPublic):
		return refused("non_public_address", v1.FailureKind_FAILURE_KIND_PERMISSION)
	case strings.Contains(err.Error(), "does not support STARTTLS"):
		return refused("tls_required", v1.FailureKind_FAILURE_KIND_PERMISSION)
	case strings.HasSuffix(err.Error(), "server does not support SMTP AUTH"),
		errors.Is(err, mail.ErrPlainAuthNotSupported), errors.Is(err, smtpclient.ErrUnencrypted):
		return refused("authentication_unavailable", v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return refused("invalid_certificate", v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return refused("invalid_certificate", v1.FailureKind_FAILURE_KIND_PERMISSION)
	}
	if reply, ok := errors.AsType[*textproto.Error](err); ok {
		switch reply.Code {
		case 530, 534, 535, 538:
			return refused("sender_configuration", v1.FailureKind_FAILURE_KIND_AUTHENTICATION)
		case 552:
			if permanent == "recipient_rejected" && strings.Contains(strings.ToLower(reply.Msg), "size") {
				return refused("message_too_large", v1.FailureKind_FAILURE_KIND_VALIDATION)
			}
		}
		switch reply.Code / 100 {
		case 5:
			return refused(permanent, v1.FailureKind_FAILURE_KIND_VALIDATION)
		case 4:
			text := strings.ToLower(reply.Msg)
			switch {
			case strings.Contains(text, "quota") && (strings.Contains(text, "daily") || strings.Contains(text, "24")):
				return refused("quota_exceeded", v1.FailureKind_FAILURE_KIND_QUOTA)
			case strings.Contains(text, "sending rate"), strings.Contains(text, "rate limit"),
				strings.Contains(text, "throttl"), strings.Contains(text, "too many messages"),
				strings.Contains(text, "too fast"):
				return refused("throttled", v1.FailureKind_FAILURE_KIND_THROTTLED)
			}
		}
	}
	return refused("transport_failure", v1.FailureKind_FAILURE_KIND_UNSPECIFIED)
}
