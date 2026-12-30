package integrations

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

// Provider is what a Registry runs: the manifest of a provider and the adapter of each group of operations
// it offers, nil for the rest. Register refuses a Provider whose manifest and adapters say different things.
//
// To change one operation of a Provider, put another adapter in its field.
type Provider struct {
	Manifest *v1.ProviderManifest

	SMS               SMSExecutor
	Email             EmailExecutor
	WhatsApp          WhatsAppExecutor
	WhatsAppTemplates WhatsAppTemplateLister
	MobilePush        MobilePushExecutor
	Telegram          TelegramExecutor
	Callbacks         CallbackExecutor
	Hooks             HookConfigurer
	OAuth             OAuthExecutor
	ConsentForms      ConsentFormLister
	ImportStreams     ImportStreamReader
	Topics            TopicSubscriber
	Notifications     NotificationResolver
	EventSource       EventSourceNormalizer
	AdAudiences       AdAudienceExecutor
	AdSpend           AdSpendReader
	WarehouseFeed     WarehouseFeedExecutor

	// These need no declaration in the manifest: the adapter alone offers them.
	Options    OptionLister
	Connection ConnectionChecker
	Settings   SettingsMigrator
}
