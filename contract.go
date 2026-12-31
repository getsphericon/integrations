// Package integrations is the contract between the callers of provider operations and the adapters that
// carry them out: package executor runs the adapters, embedded or behind gRPC.
package integrations

import (
	"context"
	"errors"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ErrInvalidRequest means that the caller built a request no adapter takes, so that no adapter saw it.
// A send answers such a request with a refusal instead, since an execution error leaves its acceptance unknown.
var ErrInvalidRequest = errors.New("invalid executor request")

// MaxCallDuration is the longest a call of an executor lasts: a list is as long as the caller reads
// it, and then takes one upload. A load of a Warehouse feed is bounded by it too.
const MaxCallDuration = 15 * time.Minute

// Executor carries out every operation of the contract, embedded as an executor.Registry or remote. One that the
// provider does not offer is answered as unsupported. A caller of a few operations
// takes the interfaces below that name them. An empty executor.Registry offers nothing, and so stands in for an
// executor in a test: embed it and write the operations the test needs.
type Executor interface {
	ListProviders(context.Context) ([]*v1.ProviderManifest, error)
	SMSExecutor
	EmailExecutor
	WhatsAppExecutor
	WhatsAppTemplateLister
	MobilePushExecutor
	TelegramExecutor
	CallbackExecutor
	HookConfigurer
	OAuthExecutor
	OptionLister
	ConnectionChecker
	SettingsMigrator
	ConsentFormLister
	ImportStreamReader
	TopicSubscriber
	NotificationResolver
	EventSourceNormalizer
	AdAudienceExecutor
	AdSpendReader
	WarehouseFeedExecutor
}
