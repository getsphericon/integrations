package integrations_test

import (
	"context"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type manifestOnly struct{ manifest *v1.ProviderManifest }

func (p manifestOnly) Manifest() *v1.ProviderManifest { return p.manifest }

type templateLister struct{ manifestOnly }

func (templateLister) ListWhatsAppTemplates(context.Context, *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return &v1.ListWhatsAppTemplatesResponse{}, nil
}

func TestRegisterRefusesTemplatesWithoutTheirOperation(t *testing.T) {
	declared := manifestOnly{&v1.ProviderManifest{
		ProviderId: "templates", DisplayName: "x", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES},
	}}
	if err := integrations.NewRegistry().Register(declared); err == nil {
		t.Fatal("want a refusal of a manifest without the operation")
	}
	if err := integrations.NewRegistry().Register(templateLister{declared}); err != nil {
		t.Fatal(err)
	}
}
