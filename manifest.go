package integrations

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// validateManifest checks what a manifest says by itself, whoever it is read from.
func validateManifest(manifest *v1.ProviderManifest) error {
	if manifest.GetProviderId() == "" || manifest.GetDisplayName() == "" ||
		(len(manifest.GetCapabilities()) == 0 && manifest.GetDataSource() == nil && manifest.GetAdAudiences() == nil && manifest.GetAdSpend() == nil) {
		return errors.New("invalid provider manifest")
	}
	if err := cmp.Or(validateRequestHeaders(manifest.GetRequestHeaders()), validateCategories(manifest.GetCategories()),
		validateOAuthSetup(manifest)); err != nil {
		return fmt.Errorf("provider %q: %w", manifest.GetProviderId(), err)
	}
	return nil
}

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
		case "cookie", "set-cookie", "proxy-authorization", "forwarded", "x-real-ip", "true-client-ip", "cf-connecting-ip",
			"x-client-ip", "x-original-forwarded-for":
			return errors.New("request header " + name + " cannot be passed to an adapter")
		}
		if strings.HasPrefix(name, "x-forwarded-") || strings.HasPrefix(name, "x-amzn-oidc-") {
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
