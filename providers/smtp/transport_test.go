package smtp_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"testing"

	"code.dny.dev/ssrf"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/smtp"
)

type relayDelivery struct {
	mime []byte
	tls  bool
}

type controlledSession struct {
	smtpSession
	conn              *gosmtp.Conn
	deliveries        chan relayDelivery
	dropAfterDelivery bool
}

func (s *controlledSession) Data(r io.Reader) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	_, encrypted := s.conn.TLSConnectionState()
	s.deliveries <- relayDelivery{mime: body, tls: encrypted}
	if s.dropAfterDelivery {
		return s.conn.Conn().Close()
	}
	return nil
}

func TestRelayTransportAndAcceptance(t *testing.T) {
	// Use the standard loopback TLS fixture and trust its certificate only in this test.
	certSource := httptest.NewTLSServer(nil)
	t.Cleanup(certSource.Close)
	cert := certSource.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certSource.Certificate())
	publicLoopback := ssrf.New(ssrf.WithAnyPort(), ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.0/8")))

	const accepted = v1.SendOutcome_SEND_OUTCOME_ACCEPTED
	const refused = v1.SendOutcome_SEND_OUTCOME_REFUSED
	const unconfirmed = v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED

	for name, tc := range map[string]struct {
		startTLS, implicitTLS, trustRelay, public, allowPrivate bool
		dropAfterDelivery                                       bool
		outcome                                                 v1.SendOutcome
		diagnostic                                              v1.Diagnostic
		delivered                                               bool
	}{
		"private clear relay":    {allowPrivate: true, outcome: accepted, delivered: true},
		"private address denied": {outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_NON_PUBLIC_ADDRESS},
		"public relay requires STARTTLS": {
			public: true, outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_TLS_REQUIRED,
		},
		"public STARTTLS relay": {
			public: true, startTLS: true, trustRelay: true, outcome: accepted, delivered: true,
		},
		"public implicit TLS relay": {
			public: true, implicitTLS: true, trustRelay: true, outcome: accepted, delivered: true,
		},
		"untrusted STARTTLS relay": {
			public: true, startTLS: true, outcome: refused, diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_CERTIFICATE,
		},
		"lost acknowledgement after DATA": {
			allowPrivate: true, dropAfterDelivery: true, outcome: unconfirmed, delivered: true,
			diagnostic: v1.Diagnostic_DIAGNOSTIC_ACCEPTANCE_UNKNOWN,
		},
	} {
		for _, mode := range []string{"embedded", "remote"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				deliveries := make(chan relayDelivery, 2)
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				addr := listener.Addr().(*net.TCPAddr)
				relay := gosmtp.NewServer(gosmtp.BackendFunc(func(conn *gosmtp.Conn) (gosmtp.Session, error) {
					return &controlledSession{conn: conn, deliveries: deliveries, dropAfterDelivery: tc.dropAfterDelivery}, nil
				}))
				conn := smtp.Connection{Public: ssrf.New(ssrf.WithAnyPort())}
				if tc.public {
					conn.Public = publicLoopback
				}
				if tc.trustRelay {
					conn.RootCAs = roots
				}
				tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
				if tc.startTLS {
					relay.TLSConfig = tlsConfig
				}
				if tc.implicitTLS {
					conn.ImplicitTLSPort = addr.Port
					listener = tls.NewListener(listener, tlsConfig)
				}
				done := make(chan error, 1)
				go func() { done <- relay.Serve(listener) }()
				t.Cleanup(func() {
					_ = relay.Close()
					// A refused request can finish before Serve registers its listener.
					_ = listener.Close()
					if err := <-done; err != nil && !errors.Is(err, gosmtp.ErrServerClosed) {
						t.Errorf("relay: %v", err)
					}
				})

				registry := executor.NewRegistry()
				if err := registry.Register(smtp.New(conn, tc.allowPrivate)); err != nil {
					t.Fatal(err)
				}
				var sender integrations.EmailExecutor = registry
				if mode == "remote" {
					sender = integrationstest.Remote(t, registry)
				}
				host, port, err := net.SplitHostPort(addr.String())
				if err != nil {
					t.Fatal(err)
				}
				raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\n\r\nMessage\r\n")
				report, err := sender.SendEmail(t.Context(), &v1.SendEmailRequest{
					Account:      &v1.Account{ProviderId: smtp.ID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"host": host, "port": port})},
					EnvelopeFrom: "sender@example.com", EnvelopeTo: []string{"recipient@example.com"}, Mime: raw,
				})
				if err != nil || report.GetResult().GetOutcome() != tc.outcome || report.GetResult().GetDiagnostic() != tc.diagnostic {
					t.Fatalf("send returned %v, %v, want %v and %v", report, err, tc.outcome, tc.diagnostic)
				}
				if tc.delivered {
					select {
					case delivery := <-deliveries:
						if !bytes.Equal(delivery.mime, raw) || delivery.tls != (tc.startTLS || tc.implicitTLS) {
							t.Errorf("relay received MIME %q over TLS=%v", delivery.mime, delivery.tls)
						}
					default:
						t.Fatal("relay did not receive the message")
					}
				}
				if len(deliveries) != 0 {
					t.Fatal("relay received an unexpected delivery")
				}
			})
		}
	}
}
