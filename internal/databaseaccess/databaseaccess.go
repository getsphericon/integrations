// Package databaseaccess holds what every provider of a customer's own database does with the settings a
// member types, before it speaks the database's protocol.
package databaseaccess

import (
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync/atomic"

	"golang.org/x/net/idna"
)

const maxHost = 253

var (
	// ErrCertificate is text that holds no certificate, or one that cannot be read.
	ErrCertificate = errors.New("the CA certificate cannot be read")
	// ErrReceived ends a connection of Limit.
	ErrReceived = errors.New("the database sent too much")

	privateName    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}(\.[a-zA-Z0-9_-]{1,63})*$`)
	pemCertificate = regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----(.*?)-----END CERTIFICATE-----`)
)

// Host is the name or the IP address typed, in the one form that identifies the server.
func Host(typed string) (string, bool) {
	typed = strings.TrimSpace(typed)
	if addr, err := netip.ParseAddr(strings.Trim(typed, "[]")); err == nil {
		return addr.WithZone("").Unmap().String(), addr.Zone() == ""
	}
	// A name of a private network may hold what a domain name may not, such as an underscore.
	if name := strings.TrimSuffix(typed, "."); privateName.MatchString(name) {
		return strings.ToLower(name), len(name) <= maxHost
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(typed, "."))
	if err != nil || host == "" {
		return "", false
	}
	return strings.ToLower(host), true
}

// Authorities are the certificates pasted. None are pasted in a blank text, and the pool is nil then: the
// system's own authorities apply.
func Authorities(pasted string) (*x509.CertPool, error) {
	if strings.TrimSpace(pasted) == "" {
		return nil, nil
	}
	// A form's field can turn the line breaks of a pasted certificate into spaces.
	pool := x509.NewCertPool()
	blocks := pemCertificate.FindAllStringSubmatch(pasted, -1)
	for _, block := range blocks {
		der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(block[1]), ""))
		if err != nil {
			return nil, ErrCertificate
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, ErrCertificate
		}
		pool.AddCert(certificate)
	}
	if len(blocks) == 0 {
		return nil, ErrCertificate
	}
	return pool, nil
}

// Limit ends conn once it has sent this many bytes.
func Limit(conn net.Conn, bytes int64) net.Conn {
	limited := &limitedConn{Conn: conn}
	limited.left.Store(bytes)
	return limited
}

type limitedConn struct {
	net.Conn
	left atomic.Int64
}

func (c *limitedConn) Read(p []byte) (int, error) {
	left := c.left.Load()
	if left <= 0 {
		_ = c.Close()
		return 0, ErrReceived
	}
	n, err := c.Conn.Read(p[:min(int64(len(p)), left)])
	c.left.Add(-int64(n))
	return n, err
}
