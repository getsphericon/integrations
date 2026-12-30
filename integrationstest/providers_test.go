package integrationstest_test

import (
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestEveryProviderOfThePackageRegisters(t *testing.T) {
	for name, provider := range map[string]integrations.Provider{
		"account feed":               integrationstest.AccountFeed{}.Provider(),
		"account feed, account free": integrationstest.AccountFeed{AccountFree: true}.Provider(),
		"ad platform":                (&integrationstest.AdPlatform{}).Provider(),
		"changing feed":              (&integrationstest.ChangingFeed{}).Provider(),
		"customer feed":              integrationstest.CustomerFeed{}.Provider(),
		"email":                      integrationstest.InstalledEmail().Provider(),
		"event feed":                 integrationstest.EventFeed(),
		"keyed feed":                 (&integrationstest.KeyedFeed{}).Provider(),
		"lifecycle support desk":     (&integrationstest.LifecycleSupportDesk{}).Provider(),
		"managed support desk":       (&integrationstest.ManagedSupportDesk{}).Provider(),
		"history support desk":       integrationstest.HistorySupportDesk{}.Provider(),
		"reference support desk":     integrationstest.ReferenceSupportDesk{}.Provider(),
		"support desk":               integrationstest.SupportDesk{}.Provider(),
		"warehouse":                  (&integrationstest.Warehouse{}).Provider(),
		"versioned mail 1":           integrationstest.NewVersionedMail(1).Provider(),
		"versioned mail 2":           integrationstest.NewVersionedMail(2).Provider(),
	} {
		if err := executor.NewRegistry().Register(provider); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
