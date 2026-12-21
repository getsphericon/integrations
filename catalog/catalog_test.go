package catalog_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/catalog"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/segment"
	"google.golang.org/protobuf/proto"
)

func TestCatalogManifestsMatchAcrossExecutors(t *testing.T) {
	options := catalog.Options{ProviderOptions: `{"smtp":{"allowPrivateHosts":true}}`}
	embedded, err := catalog.New(options)
	if err != nil {
		t.Fatal(err)
	}
	remoteRegistry, err := catalog.New(options)
	if err != nil {
		t.Fatal(err)
	}

	local := listByID(t, embedded)
	remote := listByID(t, integrationstest.Remote(t, remoteRegistry))
	want := []string{
		"mailgun", "make", "meta", "n8n", "plivo", "postmark", "rudderstack",
		"segment", "ses", "shopify", "smtp", "telegram", "twilio", "vonage", "zapier",
	}
	if ids := slices.Sorted(maps.Keys(local)); !slices.Equal(ids, want) {
		t.Fatalf("bundled provider IDs = %v, want %v", ids, want)
	}
	if !maps.EqualFunc(local, remote, func(a, b *v1.ProviderManifest) bool {
		return proto.Equal(a, b)
	}) {
		t.Fatal("embedded and gRPC manifests differ")
	}

	for id, capability := range map[string]v1.Capability{
		"n8n":     v1.Capability_CAPABILITY_HTTP_API_GUIDE,
		"segment": v1.Capability_CAPABILITY_EVENT_SOURCE,
		"shopify": v1.Capability_CAPABILITY_COMMERCE_SYNC,
	} {
		if !slices.Contains(local[id].GetCapabilities(), capability) {
			t.Errorf("%s does not advertise %s", id, capability)
		}
	}
}

func TestCatalogRejectsMalformedProviderOptions(t *testing.T) {
	for _, test := range []struct{ config, want string }{
		{`{"telegram":{"apiURL":"https://user:private-value@example.com"}}`, "telegram.apiURL"},
		{`{"twilio":{"endpoint":"https://example.com/?hidden=private-value"}}`, "twilio.endpoint"},
		{`{"smtp":{"allowPrivateHosts":"private-value"}}`, "smtp.allowPrivateHosts"},
		{`{"smtp":{"allowPrivateHosts":null}}`, "smtp.allowPrivateHosts"},
		{`{"private-value":{"endpoint":"http://example.com"}}`, "unknown Provider ID"},
		{`{"smtp":{"private-value":true}}`, "unknown option for smtp"},
		{`null`, "JSON object"},
	} {
		_, err := catalog.New(catalog.Options{ProviderOptions: test.config})
		if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private-value") {
			t.Errorf("want redacted error identifying %s, got %v", test.want, err)
		}
	}
}

func TestCatalogRejectsDuplicateProviderID(t *testing.T) {
	registry, err := catalog.New(catalog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(segment.New()); err == nil || !strings.Contains(err.Error(), "segment") {
		t.Fatalf("duplicate registration must identify the conflicting provider, got %v", err)
	}
}

func listByID(t *testing.T, executor integrations.Executor) map[string]*v1.ProviderManifest {
	t.Helper()
	manifests, err := executor.ListProviders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]*v1.ProviderManifest, len(manifests))
	for _, manifest := range manifests {
		id := manifest.GetProviderId()
		if _, duplicate := byID[id]; duplicate {
			t.Fatalf("catalog lists provider %q twice", id)
		}
		byID[id] = manifest
	}
	return byID
}
