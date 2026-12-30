package integrations

import (
	"context"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ByCredentials is the access to an account that has credentials.
func ByCredentials(values map[string]string) *v1.Account_Credentials {
	return &v1.Account_Credentials{Credentials: &v1.Credentials{Values: values}}
}

// OptionLister reads account-bound setup choices without changing external
// state. Implementations must check dependency values and account authorization
// for exact lookups as well as for search. Page tokens must be valid only for
// the account, source, dependencies and search that issued them.
type OptionLister interface {
	ListOptions(context.Context, *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error)
}

// ConnectionChecker inspects the account without sending messages or changing
// external state. A check for a Warehouse feed may make a table of its own and drops it again.
type ConnectionChecker interface {
	CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error)
}

// OAuthExecutor performs provider-specific OAuth operations.
type OAuthExecutor interface {
	OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error)
}

// HookConfigurer registers a sender's hook URL at the provider and releases it. A manifest declares both
// operations with CAPABILITY_HOOK_SETUP.
type HookConfigurer interface {
	ConfigureHook(context.Context, *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error)
	InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error)
}

// SettingsMigrator translates one stored account or use without provider side effects.
// An implementation must never create credentials, change account identity or log settings.
type SettingsMigrator interface {
	MigrateSettings(context.Context, *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error)
}

// ReadsSettings reports whether the adapter of manifest reads settings of version. Every operation
// that carries settings accepts such a version, and the adapter translates it to its present form.
func ReadsSettings(manifest *v1.ProviderManifest, version uint32) bool {
	return slices.Contains(manifest.GetSettingsVersionsRead(), version)
}
