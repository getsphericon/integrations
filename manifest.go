package integrations

import (
	"errors"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// headerName is an HTTP field name, a token of RFC 9110.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// validateRequestHeaders refuses the headers that carry the browser's or a proxy's own credentials or
// addresses, which a caller must never hand to an adapter. Authorization itself is the sender's, and
// some Providers sign with it.
func validateRequestHeaders(headers []string) error {
	seen := make(map[string]struct{}, len(headers))
	for _, header := range headers {
		name := strings.ToLower(header)
		if !headerName.MatchString(header) {
			return errors.New("malformed request header name")
		}
		if _, repeated := seen[name]; repeated {
			return errors.New("repeated request header name")
		}
		seen[name] = struct{}{}
		switch name {
		case "cookie", "proxy-authorization", "forwarded", "x-real-ip":
			return errors.New("request header " + name + " cannot be passed to an adapter")
		}
		if strings.HasPrefix(name, "x-forwarded-") {
			return errors.New("request header " + name + " cannot be passed to an adapter")
		}
	}
	return nil
}

func validateCategories(categories []*v1.Category) error {
	seen := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		if !validSourceResource(seen, category.GetId(), category.GetTitle()) {
			return errors.New("invalid or repeated category")
		}
	}
	return nil
}
