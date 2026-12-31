package smtp_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http/httptest"
	"net/netip"
	"testing"

	"code.dny.dev/ssrf"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
)

// authSession is a relay session that offers exactly the mechanisms in offered and accepts one login.
type authSession struct {
	smtpSession
	offered  []string
	username string
	password string
	attempts chan string
}

func (s *authSession) AuthMechanisms() []string { return s.offered }

func (s *authSession) Auth(mech string) (sasl.Server, error) {
	check := func(username, password string) error {
		s.attempts <- mech
		if username != s.username || password != s.password {
			return gosmtp.ErrAuthFailed
		}
		return nil
	}
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(func(_, username, password string) error { return check(username, password) }), nil
	case sasl.Login:
		return &loginServer{check: check}, nil
	}
	return nil, gosmtp.ErrAuthUnknownMechanism
}

// loginServer is the server side of the LOGIN mechanism, which go-sasl implements for clients only.
type loginServer struct {
	check    func(username, password string) error
	username string
	step     int
}

func (s *loginServer) Next(response []byte) ([]byte, bool, error) {
	s.step++
	switch s.step {
	case 1:
		return []byte("Username:"), false, nil
	case 2:
		s.username = string(response)
		return []byte("Password:"), false, nil
	}
	return nil, true, s.check(s.username, string(response))
}

// TestRelayAuthMechanism pins that the mechanism is the one go-mail picks from what the relay offers,
// and that a mechanism sent in clear is never used without TLS.
func TestRelayAuthMechanism(t *testing.T) {
	certSource := httptest.NewTLSServer(nil)
	t.Cleanup(certSource.Close)
	cert := certSource.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certSource.Certificate())
	publicLoopback := ssrf.New(ssrf.WithAnyPort(), ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")))

	const accepted = v1.SendOutcome_SEND_OUTCOME_ACCEPTED
	const refused = v1.SendOutcome_SEND_OUTCOME_REFUSED
	const password = "relay-secret"

	for name, tc := range map[string]struct {
		offered    []string
		startTLS   bool
		password   string
		outcome    v1.SendOutcome
		diagnostic v1.Diagnostic
		mechanism  string
	}{
		"LOGIN only over TLS":        {offered: []string{sasl.Login}, startTLS: true, password: password, outcome: accepted, mechanism: sasl.Login},
		"PLAIN only over TLS":        {offered: []string{sasl.Plain}, startTLS: true, password: password, outcome: accepted, mechanism: sasl.Plain},
		"PLAIN and LOGIN over TLS":   {offered: []string{sasl.Login, sasl.Plain}, startTLS: true, password: password, outcome: accepted, mechanism: sasl.Plain},
		"PLAIN without TLS":          {offered: []string{sasl.Plain}, password: password, outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE},
		"LOGIN without TLS":          {offered: []string{sasl.Login}, password: password, outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE},
		"no usable mechanism in TLS": {offered: []string{"XOAUTH2"}, startTLS: true, password: password, outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE},
		"wrong password":             {offered: []string{sasl.Login}, startTLS: true, password: "other", outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, mechanism: sasl.Login},
	} {
		for _, mode := range []string{"embedded", "remote"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				attempts := make(chan string, 4)
				relay := gosmtp.NewServer(gosmtp.BackendFunc(func(*gosmtp.Conn) (gosmtp.Session, error) {
					return &authSession{
						smtpSession: smtpSession{data: make(chan []byte, 1)},
						offered:     tc.offered, username: "relay-user", password: tc.password, attempts: attempts,
					}, nil
				}))
				// The fixture offers AUTH in clear so that the refusal below is the client's, not the fixture's.
				relay.AllowInsecureAuth = true
				conn := smtp.Connection{Public: ssrf.New(ssrf.WithAnyPort())}
				if tc.startTLS {
					relay.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
					conn.Public, conn.RootCAs = publicLoopback, roots
				}
				done := make(chan error, 1)
				go func() { done <- relay.Serve(listener) }()
				t.Cleanup(func() {
					_ = relay.Close()
					_ = listener.Close()
					if err := <-done; err != nil && !errors.Is(err, gosmtp.ErrServerClosed) {
						t.Errorf("relay: %v", err)
					}
				})

				registry := executor.NewRegistry()
				if err := registry.Register(smtp.New(conn, !tc.startTLS)); err != nil {
					t.Fatal(err)
				}
				var sender integrations.EmailExecutor = registry
				if mode == "remote" {
					sender = integrationstest.Remote(t, registry)
				}
				host, port, err := net.SplitHostPort(listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				report, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
					Account: &v1.Account{
						ProviderId: smtp.ID, SettingsVersion: 1,
						Access: integrations.ByCredentials(map[string]string{"host": host, "port": port, "username": "relay-user", "password": password}),
					},
					EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"},
					Mime: []byte("From: sender@example.com\r\nTo: recipient@example.com\r\n\r\nMessage\r\n"),
				})
				if err != nil || report.GetResult().GetOutcome() != tc.outcome || report.GetResult().GetDiagnostic() != tc.diagnostic {
					t.Fatalf("send returned %v, %v, want %v and %v", report, err, tc.outcome, tc.diagnostic)
				}
				var used string
				select {
				case used = <-attempts:
				default:
				}
				if used != tc.mechanism {
					t.Errorf("authenticated with %q, want %q", used, tc.mechanism)
				}
			})
		}
	}
}
