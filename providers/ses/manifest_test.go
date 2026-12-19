package ses_test

import (
	"testing"

	"github.com/getsphericon/integrations/providers/ses"
)

func TestManifestListsItsInboundAdapters(t *testing.T) {
	var names []string
	for _, adapter := range ses.New(nil).Manifest().GetInboundAdapters() {
		if adapter.GetSigningScheme() == "" || adapter.GetSecretSchemaJson() == "" {
			t.Fatalf("incomplete inbound adapter: %v", adapter)
		}
		names = append(names, adapter.GetName())
	}
	if len(names) != 2 || names[0] != "sns" || names[1] != "eventPublishing" {
		t.Fatalf("unexpected inbound adapters: %v", names)
	}
}
