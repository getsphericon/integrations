// Package publichttp builds the client for an address that comes from account settings.
package publichttp

import (
	"net"
	"net/http"
	"time"

	"code.dny.dev/ssrf"
)

// NewClient returns a client that connects only to public addresses, on ports 80 and 443, without a
// proxy. The caller decides what to do with redirects.
func NewClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	guard := ssrf.New()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: guard.Safe}).DialContext
	return &http.Client{Transport: transport, Timeout: 15 * time.Second}
}
