package smtp_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"net/netip"
	"testing"

	"code.dny.dev/ssrf"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/smtp"
	"github.com/stretchr/testify/assert"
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

	const password = "relay-secret"

	for name, tc := range map[string]struct {
		offered    []string
		startTLS   bool
		password   string
		want       *v1.SendResult
		mechanisms []string
	}{
		"LOGIN only over TLS":        {offered: []string{sasl.Login}, startTLS: true, password: password, want: accepted(), mechanisms: []string{sasl.Login}},
		"PLAIN only over TLS":        {offered: []string{sasl.Plain}, startTLS: true, password: password, want: accepted(), mechanisms: []string{sasl.Plain}},
		"PLAIN and LOGIN over TLS":   {offered: []string{sasl.Login, sasl.Plain}, startTLS: true, password: password, want: accepted(), mechanisms: []string{sasl.Plain}},
		"PLAIN without TLS":          {offered: []string{sasl.Plain}, password: password, want: refused(v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		"LOGIN without TLS":          {offered: []string{sasl.Login}, password: password, want: refused(v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		"no usable mechanism in TLS": {offered: []string{"XOAUTH2"}, startTLS: true, password: password, want: refused(v1.Diagnostic_DIAGNOSTIC_AUTHENTICATION_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_AUTHENTICATION)},
		"wrong password":             {offered: []string{sasl.Login}, startTLS: true, password: "other", want: refused(v1.Diagnostic_DIAGNOSTIC_SENDER_CONFIGURATION, v1.FailureKind_FAILURE_KIND_AUTHENTICATION), mechanisms: []string{sasl.Login}},
	} {
		for _, mode := range []string{"embedded", "grpc"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				attempts := make(chan string, 4)
				relay := newRelay(func(*gosmtp.Conn) gosmtp.Session {
					return &authSession{
						smtpSession: smtpSession{data: make(chan []byte, 1)},
						offered:     tc.offered, username: "relay-user", password: tc.password, attempts: attempts,
					}
				})
				// The fixture offers AUTH in clear so that the refusal below is the client's, not the fixture's.
				relay.AllowInsecureAuth = true
				conn := smtp.Connection{Public: ssrf.New(ssrf.WithAnyPort())}
				if tc.startTLS {
					relay.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
					conn.Public, conn.RootCAs = publicLoopback, roots
				}
				listener := listen(t)
				serve(t, relay, listener)

				executor := executorOf(t, mode, smtp.New(conn, !tc.startTLS))
				account := accountAt(t, listener, "username", "relay-user", "password", password)
				assertResult(t, tc.want, send(t, executor, account, plainMessage))
				var used []string
				for len(attempts) > 0 {
					used = append(used, <-attempts)
				}
				assert.Equal(t, tc.mechanisms, used)
			})
		}
	}
}
