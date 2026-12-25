package catalog_test

import (
	"strings"
	"testing"

	"github.com/getsphericon/integrations/catalog"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type manifestOnlyProvider struct {
	capability v1.Capability
}

func (p manifestOnlyProvider) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "incomplete", DisplayName: "Incomplete", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Capabilities: []v1.Capability{p.capability},
	}
}

func TestCatalogRejectsCapabilitiesWithoutOperations(t *testing.T) {
	for _, capability := range []v1.Capability{
		v1.Capability_CAPABILITY_SMS_SEND,
		v1.Capability_CAPABILITY_DELIVERY_CALLBACK,
		v1.Capability_CAPABILITY_TELEGRAM_BOT,
		v1.Capability_CAPABILITY_EMAIL_SEND,
		v1.Capability_CAPABILITY_WHATSAPP_SEND,
		v1.Capability_CAPABILITY_MOBILE_PUSH_SEND,
	} {
		t.Run(capability.String(), func(t *testing.T) {
			_, err := catalog.New(catalog.Options{}, manifestOnlyProvider{capability})
			if err == nil || !strings.Contains(err.Error(), capability.String()) {
				t.Fatalf("expected registration to explain the missing operation for %s, got %v", capability, err)
			}
		})
	}
}

type declaredSource struct {
	definition *v1.DataSourceDefinition
}

func (p declaredSource) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "help-desk", DisplayName: "Help Desk", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: p.definition,
	}
}

func TestCatalogRejectsDirectReceptionWithoutVerification(t *testing.T) {
	_, err := catalog.New(catalog.Options{}, declaredSource{&v1.DataSourceDefinition{
		ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT},
	}})
	if err == nil || !strings.Contains(err.Error(), "direct event reception") {
		t.Fatalf("expected registration to explain the missing verification operation, got %v", err)
	}
}
