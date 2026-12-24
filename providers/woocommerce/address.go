package woocommerce

import (
	"net/url"
	"path"
	"strings"

	"golang.org/x/net/idna"
)

// The maximum length of an account's id, which the address is.
const maxAddress = 255

// The parts of a WordPress address a person may paste that are below the site's own.
var siteSuffixes = []string{"wp-admin", "wp-json", "wp-login.php", "index.php"}

// normalizeAddress is the host and the path of a store's WordPress site, written one way however it
// was typed. A store is called over HTTPS on the standard port only.
func normalizeAddress(typed string) (string, bool) {
	typed = strings.TrimSpace(typed)
	if !strings.Contains(typed, "://") {
		typed = "https://" + typed
	}
	u, err := url.Parse(typed)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return "", false
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(u.Hostname(), "."))
	// A name without a dot is not a public one, and this also leaves out an IPv6 literal.
	if err != nil || !strings.Contains(host, ".") || strings.Contains(host, ":") {
		return "", false
	}
	var kept []string
	for segment := range strings.SplitSeq(path.Clean("/"+u.Path), "/") {
		if segment == "" {
			continue
		}
		if isSiteSuffix(segment) {
			break
		}
		kept = append(kept, url.PathEscape(segment))
	}
	address := strings.Join(append([]string{strings.ToLower(host)}, kept...), "/")
	return address, len(address) <= maxAddress
}

// reportedAddress is an address a site gives itself, written as a typed one is. A WordPress behind a
// proxy that ends TLS may say "http".
func reportedAddress(value any) (string, bool) {
	raw, _ := value.(string)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
		if u.Port() == "80" {
			u.Host = u.Hostname()
		}
	}
	return normalizeAddress(u.String())
}

func isSiteSuffix(segment string) bool {
	for _, suffix := range siteSuffixes {
		if strings.EqualFold(segment, suffix) {
			return true
		}
	}
	return false
}
