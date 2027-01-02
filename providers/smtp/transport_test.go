package smtp_test

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"testing"

	"code.dny.dev/ssrf"
	gosmtp "github.com/emersion/go-smtp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	for name, tc := range map[string]struct {
		startTLS, implicitTLS, trustRelay, public, allowPrivate bool
		dropAfterDelivery                                       bool
		want                                                    *v1.SendResult
		delivered                                               bool
	}{
		"private clear relay":    {allowPrivate: true, want: accepted(), delivered: true},
		"private address denied": {want: refused(v1.Diagnostic_DIAGNOSTIC_NON_PUBLIC_ADDRESS, v1.FailureKind_FAILURE_KIND_PERMISSION)},
		"public relay requires STARTTLS": {
			public: true, want: refused(v1.Diagnostic_DIAGNOSTIC_TLS_REQUIRED, v1.FailureKind_FAILURE_KIND_PERMISSION),
		},
		"public STARTTLS relay": {
			public: true, startTLS: true, trustRelay: true, want: accepted(), delivered: true,
		},
		"public implicit TLS relay": {
			public: true, implicitTLS: true, trustRelay: true, want: accepted(), delivered: true,
		},
		"untrusted STARTTLS relay": {
			public: true, startTLS: true, want: refused(v1.Diagnostic_DIAGNOSTIC_INVALID_CERTIFICATE, v1.FailureKind_FAILURE_KIND_PERMISSION),
		},
		"lost acknowledgement after DATA": {
			allowPrivate: true, dropAfterDelivery: true, want: unconfirmed(), delivered: true,
		},
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				deliveries := make(chan relayDelivery, 2)
				listener := listen(t)
				relay := newRelay(func(conn *gosmtp.Conn) gosmtp.Session {
					return &controlledSession{conn: conn, deliveries: deliveries, dropAfterDelivery: tc.dropAfterDelivery}
				})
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
					conn.ImplicitTLSPort = listener.Addr().(*net.TCPAddr).Port
					listener = tls.NewListener(listener, tlsConfig)
				}
				serve(t, relay, listener)

				executor := executorOf(t, mode, smtp.New(conn, tc.allowPrivate))
				assertResult(t, tc.want, send(t, executor, accountAt(t, listener), plainMessage))
				if !tc.delivered {
					assert.Empty(t, deliveries)
					return
				}
				require.Len(t, deliveries, 1)
				delivery := <-deliveries
				assert.Equal(t, plainMessage, string(delivery.mime))
				assert.Equal(t, tc.startTLS || tc.implicitTLS, delivery.tls)
			})
		}
	}
}
