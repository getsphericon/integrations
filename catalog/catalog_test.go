package catalog_test

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
		"360dialog", "acuity", "amocrm", "aws-sms", "bigcommerce", "bird", "bitrix24", "brevo", "calcom", "calendly",
		"chargebee", "clickhouse", "cloudpayments", "eventbrite", "getcourse", "google-ads", "google-lead-forms", "help-scout", "hubspot",
		"infobip", "insales", "intercom", "jotform", "judge-me", "kajabi", "magento", "mailgun", "mailjet", "make",
		"meta", "meta-ads", "meta-lead-ads", "n8n", "onesignal", "paddle", "pipedrive", "plivo", "postgres", "postmark",
		"pusher-beams", "recurly", "resend", "retailcrm", "rudderstack", "salesforce", "segment", "sendgrid", "ses",
		"shopify", "sinch", "smsc", "smsru", "smtp", "smtp2go", "socketlabs", "square", "squarespace", "stripe",
		"tally", "teachable", "telegram", "telegram-ads", "telnyx", "tilda", "twilio", "typeform", "unisender-go", "usedesk", "vk-ads", "vonage", "webflow", "wix",
		"woocommerce", "yandex-audience", "zapier", "zendesk",
	}
	if ids := slices.Sorted(maps.Keys(local)); !slices.Equal(ids, want) {
		t.Fatalf("bundled provider IDs = %v, want %v", ids, want)
	}
	if !maps.EqualFunc(local, remote, func(a, b *v1.ProviderManifest) bool {
		return proto.Equal(a, b)
	}) {
		t.Fatal("embedded and gRPC manifests differ")
	}

	for _, id := range []string{
		"bigcommerce", "calcom", "calendly", "chargebee", "google-lead-forms", "help-scout", "hubspot", "intercom", "magento", "meta-lead-ads", "n8n",
		"paddle", "pipedrive", "recurly", "salesforce", "segment", "shopify", "stripe", "tally", "typeform", "woocommerce", "zendesk",
	} {
		if local[id].GetDataSource() == nil {
			t.Errorf("%s does not declare its Data source definition", id)
		}
	}
}

func TestCatalogRejectsMalformedProviderOptions(t *testing.T) {
	for _, test := range []struct{ config, want string }{
		{`{"telegram":{"apiURL":"https://user:private-value@example.com"}}`, "telegram.apiURL"},
		{`{"twilio":{"endpoint":"https://example.com/?hidden=private-value"}}`, "twilio.endpoint"},
		{`{"smtp":{"allowPrivateHosts":"private-value"}}`, "smtp.allowPrivateHosts"},
		{`{"smtp":{"allowPrivateHosts":null}}`, "smtp.allowPrivateHosts"},
		{`{"postgres":{"allowPrivateHosts":"yes"}}`, "postgres.allowPrivateHosts"},
		{`{"clickhouse":{"allowPrivateHosts":1}}`, "clickhouse.allowPrivateHosts"},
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

// The shared suite runs in each adapter's own package, so a version an adapter declares and no
// package saved an example of is caught here.
func TestEveryBundledProviderKeepsAnExampleOfEachSettingsVersion(t *testing.T) {
	registry, err := catalog.New(catalog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for id, manifest := range listByID(t, registry) {
		// A setup guide declares no operation that could carry settings.
		if len(manifest.GetCapabilities()) == 0 && proto.Equal(manifest.GetDataSource(), &v1.DataSourceDefinition{}) {
			continue
		}
		for _, version := range manifest.GetSettingsVersionsRead() {
			found, err := filepath.Glob(fmt.Sprintf("../providers/*/testdata/settings/%s/v%d.json", id, version))
			if err != nil || len(found) != 1 {
				t.Errorf("%s has no saved example of settings version %d: %v", id, version, err)
			}
		}
	}
}

func TestEveryProviderHasAREADME(t *testing.T) {
	packages, err := os.ReadDir("../providers")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range packages {
		if _, err := os.Stat("../providers/" + entry.Name() + "/README.md"); err != nil {
			t.Errorf("providers/%s has no README.md", entry.Name())
		}
	}
}

// The shared suite runs in each adapter's own package, so an adapter that records won deals and is not held to it
// is caught here.
func TestEveryAdapterWithWonDealsIsHeldToTheirContract(t *testing.T) {
	packages, err := os.ReadDir("../providers")
	if err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, entry := range packages {
		files, err := filepath.Glob("../providers/" + entry.Name() + "/*.go")
		if err != nil {
			t.Fatal(err)
		}
		var records, tested bool
		for _, file := range files {
			source, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(file, "_test.go") {
				tested = tested || strings.Contains(string(source), "integrationstest.WonDeals(")
			} else {
				records = records || strings.Contains(string(source), `"Deal Won"`)
			}
		}
		if records && !tested {
			t.Errorf("providers/%s records Deal Won and does not run integrationstest.WonDeals", entry.Name())
		}
		if tested {
			held++
		}
	}
	registry, err := catalog.New(catalog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	declared := 0
	for _, manifest := range listByID(t, registry) {
		if manifest.GetDataSource().GetReceiveEvents().GetWonDeals() {
			declared++
		}
	}
	if declared != held {
		t.Errorf("%d providers declare won deals and %d run their suite", declared, held)
	}
}
