package integrationstest_test

import (
	"maps"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// An app that writes version 1 and one that writes version 2 serve accounts of both.
func TestVersionedMail(t *testing.T) {
	for _, written := range []uint32{1, 2} {
		t.Run("writes "+strconv.Itoa(int(written)), func(t *testing.T) {
			adapter := integrationstest.NewVersionedMail(written)
			registry := executor.NewRegistry()
			if err := registry.Register(adapter.Provider()); err != nil {
				t.Fatal(err)
			}
			integrationstest.SettingsVersions(t, registry, integrationstest.VersionedMailProviderID,
				func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
					checked, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
						Account: &v1.Account{ProviderId: integrationstest.VersionedMailProviderID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
					})
					if err != nil || checked.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
						t.Fatalf("check: %v, %v", checked, err)
					}
					options, err := executor.ListOptions(t.Context(), &v1.ListOptionsRequest{
						Account: &v1.Account{ProviderId: integrationstest.VersionedMailProviderID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)}, Source: "pools",
					})
					if err != nil || len(options.GetOptions()) == 0 {
						t.Fatalf("options: %v, %v", options, err)
					}
					sent, err := executor.SendEmail(t.Context(), &v1.SendEmailRequest{
						Account:  &v1.Account{ProviderId: integrationstest.VersionedMailProviderID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
						Settings: example.Sender,
						Mime:     []byte("Subject: hi\r\n\r\nhi"), EnvelopeFrom: "news@example.com", EnvelopeTo: []string{"reader@example.com"},
					})
					if err != nil || sent.GetResult().GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
						t.Fatalf("send: %v, %v", sent, err)
					}
					deliveries := adapter.Deliveries()
					last := deliveries[len(deliveries)-1]
					if last.Version != version || last.Server != "mail.example.com" || last.Key != "fixture-key" || last.Address != "news@example.com" {
						t.Fatalf("delivery: %+v", last)
					}
					if version == written {
						return
					}
					// The edit form and the rewrite get the fields of the written version, with every value kept.
					for capability, saved := range map[v1.Capability]map[string]string{
						v1.Capability_CAPABILITY_UNSPECIFIED: example.Account,
						v1.Capability_CAPABILITY_EMAIL_SEND:  example.Sender,
					} {
						moved, err := executor.MigrateSettings(t.Context(), &v1.MigrateSettingsRequest{
							ProviderId: integrationstest.VersionedMailProviderID, SettingsVersion: version, ToVersion: written,
							Capability: capability, Settings: saved,
						})
						current := integrationstest.LoadSettingsExample(t, integrationstest.VersionedMailProviderID, written)
						want := current.Account
						if capability == v1.Capability_CAPABILITY_EMAIL_SEND {
							want = current.Sender
						}
						if err != nil || !maps.Equal(moved.GetSettings(), want) {
							t.Fatalf("translate %s: %v, %v", capability, moved, err)
						}
					}
				})
		})
	}
}

func TestSettingsExamplesMustCoverEveryVersionRead(t *testing.T) {
	dir := fstest.MapFS{"v1.json": {Data: []byte(`{"account":{"key":"k"}}`)}}
	if _, err := integrationstest.ReadSettingsExamples(dir, []uint32{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := integrationstest.ReadSettingsExamples(dir, []uint32{1, 2}); err == nil {
		t.Fatal("a version read without an example passed")
	}
}
