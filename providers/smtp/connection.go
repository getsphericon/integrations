// Package smtp sends already-rendered MIME through an SMTP relay.
package smtp

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"strings"

	"code.dny.dev/ssrf"
	"github.com/wneessen/go-mail"
)

// implicitTLSPort is the port of SMTPS: the server speaks TLS from the first byte.
const implicitTLSPort = 465

// Connection holds what differs from production in a test. Its zero value is what runs: port 465
// is the implicit TLS port, a server's certificate is checked against the system roots, and the
// real ranges say what is public. The fields exist so that a test server on a port of its own can
// stand in for port 465, a test can trust its own certificate, and a test server on loopback can
// pass for a public one; no setting, contract field or environment variable reaches them.
type Connection struct {
	// ImplicitTLSPort, when not zero, is the port treated as 465 is.
	ImplicitTLSPort int
	// RootCAs, when not nil, are the roots a server's certificate is checked against.
	RootCAs *x509.CertPool
	// Public, when not nil, is the guard whose ranges say what is public, for the guarded dialer and
	// for the TLS rule alike, in place of the real ones: a test server listens on loopback.
	Public *ssrf.Guardian
}

func (c Connection) guard() *ssrf.Guardian { return cmp.Or(c.Public, publicGuard) }

// ImplicitTLS reports whether a server on port speaks TLS from the first byte.
func (c Connection) ImplicitTLS(port int) bool {
	return port == cmp.Or(c.ImplicitTLSPort, implicitTLSPort)
}

// Options is the one place that decides how a connection to host on port is secured; the sender
// and the doctor's check both take it from here (ADR 0271).
//
//   - Port 465 is implicit TLS and never falls back to a plain connection.
//   - On every other port the policy is decided once the connection is made, for the address it
//     reached: to a public address TLS is mandatory, a server that does not offer STARTTLS is a
//     failed connection (see ExplainDialError); to a loopback or private address, or a UNIX socket,
//     STARTTLS is used when offered and a plain connection is accepted. The address connected to
//     decides, not a lookup of the name, so a name that resolves to both cannot pass as private and
//     connect in public, with the guarded dialer and without it.
//   - The configured port is the port dialled. WithTLSPortPolicy would move port 25 to 587 and keep
//     25 as a fallback in clear; WithTLSPolicy leaves the port alone.
//
// dialer, when not nil, makes the connections (the guarded dialer); the options carry it for the TLS
// of port 465 too, since go-mail dials with a custom dialer as it is given and would leave that
// connection in clear.
func (c Connection) Options(host string, port int, dialer *net.Dialer) []mail.Option {
	return c.options(host, port, dialer, nil)
}

func (c Connection) options(host string, port int, dialer *net.Dialer, track func(net.Conn)) []mail.Option {
	tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: c.RootCAs}
	opts := []mail.Option{mail.WithPort(port), mail.WithTLSConfig(tlsConfig)}
	netDialer := cmp.Or(dialer, &net.Dialer{})
	if c.ImplicitTLS(port) {
		tlsDialer := &tls.Dialer{NetDialer: netDialer, Config: tlsConfig}
		return append(opts, mail.WithSSL(), mail.WithDialContextFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := tlsDialer.DialContext(ctx, network, address)
			if err == nil && track != nil {
				track(conn)
			}
			return conn, err
		}))
	}
	// go-mail reads the policy after the connection is made and exposes no hook between the two, so
	// the dial function sets it on the client, which an option hands over.
	var client *mail.Client
	opts = append(opts, func(cl *mail.Client) error { client = cl; return nil })
	return append(opts, mail.WithDialContextFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := netDialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		// An address of a kind not known to be private stays mandatory.
		policy := mail.TLSMandatory
		switch remote := conn.RemoteAddr().(type) {
		case *net.TCPAddr:
			if !c.PublicAddress(remote.AddrPort().Addr()) {
				policy = mail.TLSOpportunistic
			}
		case *net.UnixAddr:
			// A socket is on this machine.
			policy = mail.TLSOpportunistic
		}
		client.SetTLSPolicy(policy)
		if track != nil {
			track(conn)
		}
		return conn, nil
	}))
}

// PublicAddress reports whether addr is on the public internet by the ranges of the guard: the TLS
// rule of Options asks it of the address connected to. An IPv4-mapped address is judged as the IPv4
// one it carries. So is an address in the NAT64 prefix (RFC 6052), which the guard holds to be
// non-public, since a public IPv4 relay is reached through it and its mail needs TLS as it would
// over IPv4; the guarded dialer does not take this view and still refuses the prefix.
func (c Connection) PublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if ssrf.IPv6NAT64Prefix.Contains(addr) {
		embedded := addr.As16()
		addr = netip.AddrFrom4([4]byte(embedded[12:]))
	}
	return c.guard().SafeAddr(addr) == nil
}

// ExplainDialError returns a safe explanation when the relay does not offer mandatory TLS.
func ExplainDialError(err error) error {
	if err != nil && strings.Contains(err.Error(), "does not support STARTTLS") {
		return errors.New("the server does not offer TLS (STARTTLS), and mail to a public address is never sent in clear")
	}
	return err
}
