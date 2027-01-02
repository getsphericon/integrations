package smtp

import (
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

// replying is a relay that accepts a message with a reply of its own.
type replying struct{ reply string }

func (r replying) NewSession(*gosmtp.Conn) (gosmtp.Session, error) { return r, nil }
func (replying) Reset()                                            {}
func (replying) Logout() error                                     { return nil }
func (replying) Mail(string, *gosmtp.MailOptions) error            { return nil }
func (replying) Rcpt(string, *gosmtp.RcptOptions) error            { return nil }

func (r replying) Data(body io.Reader) error {
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	return &gosmtp.SMTPError{Code: 250, EnhancedCode: gosmtp.EnhancedCode{2, 0, 0}, Message: r.reply}
}

// standIn puts the host of the test servers in the place of a relay of the service, until the test ends.
func standIn(t *testing.T, providerID, relay string) {
	t.Helper()
	relays := hosts[providerID].relays
	real := maps.Clone(relays)
	relays[relay] = "127.0.0.1"
	t.Cleanup(func() { maps.Copy(relays, real) })
}

// sendTo runs the server on a port that counts as a mail port for the test, and sends it a message, embedded or over
// gRPC, from an account of the provider with these credentials.
func sendTo(t *testing.T, mode string, backend gosmtp.Backend, provider integrations.Provider, credentials map[string]string, mime string) *v1.SendEmailResponse {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := gosmtp.NewServer(backend)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	port := listener.Addr().(*net.TCPAddr).Port
	usual := mailPorts
	mailPorts = append(slices.Clone(usual), uint16(port))
	t.Cleanup(func() { mailPorts = usual })

	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(provider))
	var sender integrations.EmailExecutor = registry
	if mode == "grpc" {
		sender = integrationstest.Remote(t, registry)
	}
	credentials = maps.Clone(credentials)
	credentials["port"] = strconv.Itoa(port)
	out, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
		Account:      &v1.Account{ProviderId: provider.Manifest.GetProviderId(), SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
		EnvelopeFrom: "news@example.com", EnvelopeTo: []string{"member@example.com"}, Mime: []byte(mime),
	})
	require.NoError(t, err)
	return out
}

func acceptedAs(id string) *v1.SendEmailResponse {
	return &v1.SendEmailResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: id}
}

// A plain SMTP account of the relay is answered as a Resend one is, which would need a login, and so TLS, here.
func TestResendAcceptanceNamesTheEmail(t *testing.T) {
	standIn(t, ResendID, "")
	const relay, id = "127.0.0.1", "56761188-7520-42d8-8898-ff6fc54ce618"
	for name, tc := range map[string]struct{ host, reply, want string }{
		"the id":        {relay, id, id},
		"a phrase":      {relay, "Ok: queued as " + id, id},
		"no id":         {relay, "Ok: queued", ""},
		"two ids":       {relay, id + " " + id, ""},
		"another relay": {"localhost", id, ""},
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				out := sendTo(t, mode, replying{tc.reply}, New(Connection{}, true), map[string]string{"host": tc.host}, "Subject: example\r\n\r\nHello\r\n")
				assert.Empty(t, cmp.Diff(acceptedAs(tc.want), out, protocmp.Transform()))
			})
		}
	}
}
