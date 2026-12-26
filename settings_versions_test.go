package integrations_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

// versionReader reads settings versions 1 and 2, writes 2 and records each call that reaches it.
type versionReader struct {
	mu    *sync.Mutex
	calls *[]string
}

func (versionReader) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "reader", DisplayName: "Reader", SettingsVersion: 2, SettingsVersionsRead: []uint32{1, 2},
		Capabilities:      []v1.Capability{v1.Capability_CAPABILITY_HOOK_SETUP},
		AccountSchemaJson: `{}`,
		Oauth:             &v1.OAuthSetup{},
		AdAudiences:       &v1.AdAudienceDefinition{},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT, NotificationReferences: true, AccountConsentForms: true,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: "orders", DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{{
				Id: "customers", DisplayName: "Customers", SyncModes: []string{"full"}, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS,
			}},
		},
	}
}

func (p versionReader) record(operation string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*p.calls = append(*p.calls, operation)
}

func (p versionReader) CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	p.record("check")
	return &v1.CheckConnectionResponse{}, nil
}

func (p versionReader) SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	p.record("sms")
	return &v1.SendSMSResponse{}, nil
}

func (p versionReader) SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	p.record("email")
	return &v1.SendEmailResponse{}, nil
}

func (p versionReader) SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	p.record("whatsapp")
	return &v1.SendWhatsAppResponse{}, nil
}

func (p versionReader) SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	p.record("telegram")
	return &v1.SendTelegramResponse{}, nil
}

func (p versionReader) AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	p.record("acknowledge")
	return &v1.AcknowledgeTelegramResponse{}, nil
}

func (p versionReader) ListOptions(context.Context, *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	p.record("options")
	return &v1.ListOptionsResponse{}, nil
}

func (p versionReader) ListConsentForms(context.Context, *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	p.record("consent forms")
	return &v1.ListConsentFormsResponse{}, nil
}

func (p versionReader) OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	p.record("oauth")
	return &v1.OAuthResponse{}, nil
}

func (p versionReader) ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	p.record("import")
	return &v1.ReadImportPageResponse{}, nil
}

func (p versionReader) SetTopicSubscription(context.Context, *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	p.record("subscription")
	return &v1.TopicSubscriptionResponse{}, nil
}

func (p versionReader) NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	p.record("normalize")
	return &v1.NormalizeEventSourceResponse{}, nil
}

func (p versionReader) ResolveNotification(context.Context, *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	p.record("resolve")
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND}}, nil
}

func (p versionReader) VerifyCallback(context.Context, *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	p.record("callback")
	return &v1.VerifyCallbackResponse{}, nil
}

func (p versionReader) ConfigureHook(context.Context, *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	p.record("configure hook")
	return &v1.ConfigureHookResponse{}, nil
}

func (p versionReader) InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	p.record("inspect hook")
	return &v1.InspectHookResponse{}, nil
}

func (p versionReader) MigrateSettings(_ context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	p.record("migrate")
	return &v1.MigrateSettingsResponse{Settings: req.GetSettings()}, nil
}

func (p versionReader) ReplaceAdAudience(_ context.Context, _ *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	p.record("replace audience")
	for _, err := range members {
		if err != nil {
			return nil, err
		}
	}
	return &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL}, nil
}

func (p versionReader) ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	p.record("read audience")
	return &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_READY}, nil
}

func (p versionReader) DeleteAdAudience(context.Context, *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	p.record("delete audience")
	return &v1.DeleteAdAudienceResponse{}, nil
}

// forwardedReader is a source whose events arrive already authenticated.
type forwardedReader struct{ versionReader }

func (forwardedReader) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "forwarded", DisplayName: "Forwarded", SettingsVersion: 2, SettingsVersionsRead: []uint32{1, 2},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_HOOK_SETUP},
		DataSource:   &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED}},
	}
}

// settingsOperations calls every operation that carries settings at one version.
func settingsOperations(ctx context.Context, executor integrations.Executor, version uint32) map[string]func() {
	const id = "reader"
	call := func(run func() error) func() { return func() { _ = run() } }
	return map[string]func(){
		"check": call(func() error {
			_, err := executor.(integrations.ConnectionChecker).CheckConnection(ctx, &v1.CheckConnectionRequest{ProviderId: id, SettingsVersion: version})
			return err
		}),
		"sms": call(func() error {
			_, err := executor.SendSMS(ctx, &v1.SendSMSRequest{ProviderId: id, SettingsVersion: version})
			return err
		}),
		"email": call(func() error {
			_, err := executor.(integrations.EmailExecutor).SendEmail(ctx, &v1.SendEmailRequest{
				ProviderId: id, SettingsVersion: version, Mime: []byte("x"), EnvelopeFrom: "a@example.com", EnvelopeTo: []string{"b@example.com"},
			})
			return err
		}),
		"whatsapp": call(func() error {
			_, err := executor.(integrations.WhatsAppExecutor).SendWhatsApp(ctx, &v1.SendWhatsAppRequest{
				ProviderId: id, SettingsVersion: version, To: "+15005550006",
				Template: &v1.WhatsAppTemplate{Name: "news", Language: "en", Category: v1.WhatsAppTemplateCategory_WHATS_APP_TEMPLATE_CATEGORY_UTILITY},
			})
			return err
		}),
		"telegram": call(func() error {
			_, err := executor.(integrations.TelegramExecutor).SendTelegram(ctx, &v1.SendTelegramRequest{ProviderId: id, SettingsVersion: version, ChatId: "1"})
			return err
		}),
		"acknowledge": call(func() error {
			_, err := executor.(integrations.TelegramExecutor).AcknowledgeTelegram(ctx, &v1.AcknowledgeTelegramRequest{ProviderId: id, SettingsVersion: version, CallbackId: "1"})
			return err
		}),
		"options": call(func() error {
			_, err := executor.(integrations.OptionLister).ListOptions(ctx, &v1.ListOptionsRequest{ProviderId: id, SettingsVersion: version, Source: "senders"})
			return err
		}),
		"consent forms": call(func() error {
			_, err := executor.(integrations.ConsentFormLister).ListConsentForms(ctx, &v1.ListConsentFormsRequest{ProviderId: id, SettingsVersion: version, AccountId: "store"})
			return err
		}),
		"oauth": call(func() error {
			_, err := executor.(integrations.OAuthExecutor).OAuth(ctx, &v1.OAuthRequest{
				ProviderId: id, SettingsVersion: version, Account: "store", Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{}},
			})
			return err
		}),
		"import": call(func() error {
			_, err := executor.(integrations.ImportStreamReader).ReadImportPage(ctx, &v1.ReadImportPageRequest{
				ProviderId: id, SettingsVersion: version, AccountId: "store", StreamId: "customers", SyncMode: "full",
			})
			return err
		}),
		"subscription": call(func() error {
			_, err := executor.(integrations.TopicSubscriber).SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{
				ProviderId: id, SettingsVersion: version, AccountId: "store", TopicId: "orders", Url: "https://example.com/receive",
			})
			return err
		}),
		"replace audience": call(func() error {
			_, err := executor.(integrations.AdAudienceExecutor).ReplaceAdAudience(ctx, &v1.AdAudienceTarget{
				ProviderId: id, SettingsVersion: version, AccountId: "store", Name: "Buyers",
			}, func(func(*v1.AdAudienceMember, error) bool) {})
			return err
		}),
		"read audience": call(func() error {
			_, err := executor.(integrations.AdAudienceExecutor).ReadAdAudience(ctx, &v1.ReadAdAudienceRequest{
				Name: "Buyers fixture", ProviderId: id, SettingsVersion: version, AccountId: "store", ExternalId: "1",
			})
			return err
		}),
		"delete audience": call(func() error {
			_, err := executor.(integrations.AdAudienceExecutor).DeleteAdAudience(ctx, &v1.DeleteAdAudienceRequest{
				Name: "Buyers fixture", ProviderId: id, SettingsVersion: version, AccountId: "store", ExternalId: "1",
			})
			return err
		}),
		"resolve": call(func() error {
			_, err := executor.(integrations.NotificationResolver).ResolveNotification(ctx, &v1.ResolveNotificationRequest{
				ProviderId: id, SettingsVersion: version, AccountId: "store", Reference: &v1.NotificationReference{Kind: "order", Id: "1", DeliveryId: "1"},
			})
			return err
		}),
		"callback": call(func() error {
			_, err := executor.(integrations.CallbackExecutor).VerifyCallback(ctx, &v1.VerifyCallbackRequest{ProviderId: id, SettingsVersion: version})
			return err
		}),
		"configure hook": call(func() error {
			_, err := executor.(integrations.HookConfigurer).ConfigureHook(ctx, &v1.ConfigureHookRequest{
				ProviderId: id, SettingsVersion: version, Action: v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/receive",
			})
			return err
		}),
		"inspect hook": call(func() error {
			_, err := executor.(integrations.HookConfigurer).InspectHook(ctx, &v1.InspectHookRequest{ProviderId: id, SettingsVersion: version})
			return err
		}),
		"normalize": call(func() error {
			_, err := executor.(integrations.EventSourceNormalizer).NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{ProviderId: "forwarded", SettingsVersion: version, Body: []byte("{}")})
			return err
		}),
	}
}

func TestEveryOperationAcceptsEachVersionReadAndNoOther(t *testing.T) {
	provider := versionReader{mu: &sync.Mutex{}, calls: &[]string{}}
	registry := integrations.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(forwardedReader{provider}); err != nil {
		t.Fatal(err)
	}
	reached := func(run func()) []string {
		provider.mu.Lock()
		*provider.calls = nil
		provider.mu.Unlock()
		run()
		provider.mu.Lock()
		defer provider.mu.Unlock()
		return slices.Clone(*provider.calls)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			for _, version := range []uint32{1, 2, 3} {
				for operation, run := range settingsOperations(t.Context(), executor, version) {
					var want []string
					if version != 3 {
						want = []string{operation}
					}
					if got := reached(run); !slices.Equal(got, want) {
						t.Errorf("%s at version %d reached %v", operation, version, got)
					}
				}
			}
		})
	}
}

func TestMigrationGoesFromAVersionReadToTheVersionWritten(t *testing.T) {
	provider := versionReader{mu: &sync.Mutex{}, calls: &[]string{}}
	registry := integrations.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	for _, move := range []struct {
		from, to uint32
		ok       bool
	}{{1, 2, true}, {3, 2, false}, {2, 1, false}} {
		result, err := registry.MigrateSettings(t.Context(), &v1.MigrateSettingsRequest{ProviderId: "reader", FromVersion: move.from, ToVersion: move.to})
		if err != nil || (result.GetIssue() == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED) != move.ok {
			t.Errorf("from %d to %d: %v, %v", move.from, move.to, result.GetIssue(), err)
		}
	}
}

type declaredVersions struct {
	written uint32
	read    []uint32
}

func (p declaredVersions) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "declared", DisplayName: "Declared", SettingsVersion: p.written, SettingsVersionsRead: p.read,
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_SMS_SEND},
	}
}

type declaredMigrator struct{ declaredVersions }

func (declaredMigrator) MigrateSettings(context.Context, *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	return &v1.MigrateSettingsResponse{}, nil
}

func TestRegistrationRefusesSettingsVersionsThatDoNotHoldTogether(t *testing.T) {
	for name, provider := range map[string]integrations.Provider{
		"nothing read":          declaredMigrator{declaredVersions{written: 1}},
		"written one not read":  declaredMigrator{declaredVersions{written: 3, read: []uint32{1, 2}}},
		"version zero read":     declaredMigrator{declaredVersions{written: 1, read: []uint32{0, 1}}},
		"version read twice":    declaredMigrator{declaredVersions{written: 1, read: []uint32{1, 1}}},
		"two without migration": declaredVersions{written: 2, read: []uint32{1, 2}},
	} {
		if err := integrations.NewRegistry().Register(provider); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
	for name, provider := range map[string]integrations.Provider{
		"one version":           declaredVersions{written: 1, read: []uint32{1}},
		"the older one written": declaredMigrator{declaredVersions{written: 1, read: []uint32{1, 2}}},
	} {
		if err := integrations.NewRegistry().Register(provider); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
