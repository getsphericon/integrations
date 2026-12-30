// Package manifest checks what the manifest of a provider declares.
package manifest

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Check checks what a manifest says by itself, whoever it is read from.
func Check(manifest *v1.ProviderManifest) error {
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

// CheckDeclarations checks the operations a manifest declares against the rest of it.
func CheckDeclarations(manifest *v1.ProviderManifest) error {
	return errors.Join(validateCapabilities(manifest), validateSettingsVersions(manifest), validateDataSource(manifest),
		validateAdAudiences(manifest), validateAdSpend(manifest), validateWarehouseFeed(manifest))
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

func validateCapabilities(manifest *v1.ProviderManifest) error {
	for _, capability := range manifest.GetCapabilities() {
		if _, known := v1.Capability_name[int32(capability)]; !known || capability == v1.Capability_CAPABILITY_UNSPECIFIED {
			return fmt.Errorf("unknown capability %s", capability)
		}
	}
	return nil
}

func HasCapability(manifest *v1.ProviderManifest, capabilities ...v1.Capability) bool {
	return slices.ContainsFunc(capabilities, func(capability v1.Capability) bool {
		return slices.Contains(manifest.GetCapabilities(), capability)
	})
}
