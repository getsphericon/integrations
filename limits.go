package integrations

import "time"

// The time limits of the operations. An executor ends a call after the limit of its operation, embedded as well
// as remote: a longer deadline of the caller does not extend it, and a shorter one holds. ListProviders has no
// limit of its own. LoadWarehouseTable, SwapWarehouseTable and ReplaceAdAudience have MaxCallDuration.
const (
	// SendTimeout bounds SendSMS, SendEmail, SendWhatsApp, SendMobilePush, SendTelegram, AcknowledgeTelegram and
	// NormalizeEventSource.
	SendTimeout = 15 * time.Second
	// CallbackTimeout bounds VerifyCallback.
	CallbackTimeout = 5 * time.Second
	// ConnectionCheckTimeout bounds a CheckConnection that names no Warehouse feed.
	ConnectionCheckTimeout = 5 * time.Second
	// FeedCheckTimeout bounds a CheckConnection that names a warehouse_feed: it makes, fills, exchanges and drops
	// tables of its own, for which a database may take 25 seconds.
	FeedCheckTimeout = 27 * time.Second
	// OptionsTimeout bounds ListOptions.
	OptionsTimeout = 5 * time.Second
	// SettingsMigrationTimeout bounds MigrateSettings.
	SettingsMigrationTimeout = 3 * time.Second
	// OAuthTimeout bounds OAuth.
	OAuthTimeout = 10 * time.Second
	// HookSetupTimeout bounds ConfigureHook and InspectHook.
	HookSetupTimeout = 15 * time.Second
	// SubscriptionTimeout bounds SetTopicSubscription and ListConsentForms.
	SubscriptionTimeout = 15 * time.Second
	// TemplatesTimeout bounds ListWhatsAppTemplates: an account's list is read page by page, up to thousands of
	// templates.
	TemplatesTimeout = time.Minute
	// ReadTimeout bounds ReadImportPage, ReadAdSpend and ResolveNotification.
	ReadTimeout = 30 * time.Second
	// AdAudienceTimeout bounds ReadAdAudience and DeleteAdAudience. ReplaceAdAudience takes a list.
	AdAudienceTimeout = 30 * time.Second
)
