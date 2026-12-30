// Package integrations exposes the same stateless provider operations to
// embedded callers and gRPC clients.
package integrations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const sendTimeout = 15 * time.Second

var errExecutorOperation = errors.New("executor operation failed")

// Executor carries out every operation of the contract, embedded as a Registry or remote. One that the
// provider does not offer is answered as unsupported. A caller of a few operations
// takes the interfaces below that name them. An empty Registry offers nothing, and so stands in for an
// executor in a test: embed it and write the operations the test needs.
type Executor interface {
	ListProviders(context.Context) ([]*integrationv1.ProviderManifest, error)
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

var _ Executor = (*Registry)(nil)

// SMSExecutor sends one SMS. An error leaves acceptance unknown. The caller must not retry that message.
type SMSExecutor interface {
	SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error)
}

// Registry executes explicitly registered providers in-process. Its catalog
// contains only static metadata.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	telemetry providerTelemetry
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]Provider), telemetry: newProviderTelemetry()}
}

func (r *Registry) Register(provider Provider) error {
	if err := validateManifest(provider.Manifest); err != nil {
		return err
	}
	id := provider.Manifest.GetProviderId()
	if err := validateDeclarations(provider); err != nil {
		return fmt.Errorf("provider %q: %w", id, err)
	}
	provider.Manifest = proto.CloneOf(provider.Manifest)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[id]; exists {
		return fmt.Errorf("provider %q is already registered", id)
	}
	r.providers[id] = provider
	return nil
}

// validateDeclarations checks what a manifest declares against itself and against the adapters beside it.
func validateDeclarations(provider Provider) error {
	manifest := provider.Manifest
	if err := errors.Join(validateCapabilities(manifest), validateSettingsVersions(manifest), validateDataSource(manifest),
		validateAdAudiences(manifest), validateAdSpend(manifest), validateWarehouseFeed(manifest)); err != nil {
		return err
	}
	var differences []error
	for _, op := range operations {
		differences = append(differences, op.validate(provider))
	}
	return errors.Join(differences...)
}

func validateCapabilities(manifest *integrationv1.ProviderManifest) error {
	for _, capability := range manifest.GetCapabilities() {
		if _, known := integrationv1.Capability_name[int32(capability)]; !known || capability == integrationv1.Capability_CAPABILITY_UNSPECIFIED {
			return fmt.Errorf("unknown capability %s", capability)
		}
	}
	return nil
}

func hasCapability(manifest *integrationv1.ProviderManifest, capabilities ...integrationv1.Capability) bool {
	return slices.ContainsFunc(capabilities, func(capability integrationv1.Capability) bool {
		return slices.Contains(manifest.GetCapabilities(), capability)
	})
}

func (r *Registry) ListProviders(ctx context.Context) ([]*integrationv1.ProviderManifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*integrationv1.ProviderManifest, 0, len(r.providers))
	for _, provider := range r.providers {
		out = append(out, proto.CloneOf(provider.Manifest))
	}
	slices.SortFunc(out, func(a, b *integrationv1.ProviderManifest) int {
		return strings.Compare(a.GetProviderId(), b.GetProviderId())
	})
	return out, nil
}

var sendSMS = operation[SMSExecutor, *integrationv1.SendSMSRequest, *integrationv1.SendSMSResponse]{
	name: "SendSMS", timeout: sendTimeout,
	of:     func(p Provider) SMSExecutor { return p.SMS },
	method: SMSExecutor.SendSMS, rpc: integrationv1.ExecutorV6ServiceClient.SendSMS,
	declared: withCapability(integrationv1.Capability_CAPABILITY_SMS_SEND),
	refuse: withRefusal(func(outcome integrationv1.SendOutcome, diagnostic integrationv1.Diagnostic, kind integrationv1.FailureKind) *integrationv1.SendSMSResponse {
		return &integrationv1.SendSMSResponse{Outcome: outcome, Diagnostic: diagnostic, FailureKind: kind}
	}),
}

func (r *Registry) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	return sendSMS.run(ctx, r, req)
}

func (r *remote) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	return sendSMS.call(ctx, r, req)
}

func (s *server) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	return sendSMS.serve(ctx, s.executor, req)
}

func safeOperationError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errExecutorOperation
	}
}
