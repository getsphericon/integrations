package integrations_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type templateLister struct{}

func (templateLister) ListWhatsAppTemplates(context.Context, *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return &v1.ListWhatsAppTemplatesResponse{}, nil
}

func TestRegisterRefusesTemplatesWithoutTheirOperation(t *testing.T) {
	provider := integrations.Provider{Manifest: &v1.ProviderManifest{
		ProviderId: "templates", DisplayName: "x", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES},
	}}
	if err := integrations.NewRegistry().Register(provider); err == nil {
		t.Fatal("want a refusal of a manifest without the operation")
	}
	provider.WhatsAppTemplates = templateLister{}
	if err := integrations.NewRegistry().Register(provider); err != nil {
		t.Fatal(err)
	}
}
