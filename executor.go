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

// Executor is the common entry point for discovery and delivery. A SendSMS
// error leaves acceptance unknown. The caller must not retry that message.
type Executor interface {
	ListProviders(context.Context) ([]*integrationv1.ProviderManifest, error)
	SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error)
}

// SMSProvider supplies one provider manifest and implements SMS delivery.
type Provider interface {
	Manifest() *integrationv1.ProviderManifest
}

type SMSProvider interface {
	Provider
	SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error)
}

type registration struct {
	manifest *integrationv1.ProviderManifest
	provider Provider
}

// Registry executes explicitly registered providers in-process. Its catalog
// contains only static metadata.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]registration
	telemetry providerTelemetry
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]registration), telemetry: newProviderTelemetry()}
}

func (r *Registry) Register(provider Provider) error {
	manifest := provider.Manifest()
	if manifest.GetProviderId() == "" || manifest.GetDisplayName() == "" ||
		(len(manifest.GetCapabilities()) == 0 && manifest.GetDataSource() == nil) {
		return errors.New("invalid provider manifest")
	}
	if err := validateRequestHeaders(manifest.GetRequestHeaders()); err != nil {
		return fmt.Errorf("provider %q: %w", manifest.GetProviderId(), err)
	}
	if err := validateCategories(manifest.GetCategories()); err != nil {
		return fmt.Errorf("provider %q: %w", manifest.GetProviderId(), err)
	}
	if err := validateSettingsVersions(provider, manifest); err != nil {
		return fmt.Errorf("provider %q: %w", manifest.GetProviderId(), err)
	}
	if err := validateDataSource(provider, manifest); err != nil {
		return fmt.Errorf("provider %q: %w", manifest.GetProviderId(), err)
	}
	if !hookSetupPaired(provider) {
		return errors.New("provider must declare hook setup exactly when it implements InspectHook and ConfigureHook")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := manifest.GetProviderId()
	if _, exists := r.providers[id]; exists {
		return fmt.Errorf("provider %q is already registered", id)
	}
	r.providers[id] = registration{manifest: proto.CloneOf(manifest), provider: provider}
	return nil
}

func (r *Registry) ListProviders(ctx context.Context) ([]*integrationv1.ProviderManifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*integrationv1.ProviderManifest, 0, len(r.providers))
	for _, provider := range r.providers {
		out = append(out, proto.CloneOf(provider.manifest))
	}
	slices.SortFunc(out, func(a, b *integrationv1.ProviderManifest) int {
		return strings.Compare(a.GetProviderId(), b.GetProviderId())
	})
	return out, nil
}

func (r *Registry) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := refuseInvalidSMSUTF8(req); refusal != nil {
		return refusal, nil
	}
	r.mu.RLock()
	provider, exists := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	sender, canSend := provider.provider.(SMSProvider)
	if !exists || !canSend || (req.GetSettingsVersion() != 0 && !ReadsSettings(provider.manifest, req.GetSettingsVersion())) {
		return &integrationv1.SendSMSResponse{
			Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_REFUSED,
			Diagnostic:  integrationv1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER,
			FailureKind: integrationv1.FailureKind_FAILURE_KIND_UNSUPPORTED,
		}, nil
	}
	response, err := observeProviderCall(ctx, r, provider, "SendSMS", req, sender.SendSMS)
	return response, safeOperationError(err)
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

// Protobuf strings must be UTF-8. Apply the same refusal in the registry and
// remote client before the request reaches either the provider or gRPC codec.
func refuseInvalidSMSUTF8(req *integrationv1.SendSMSRequest) *integrationv1.SendSMSResponse {
	if _, err := proto.Marshal(req); err != nil {
		return &integrationv1.SendSMSResponse{
			Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_REFUSED,
			Diagnostic:  integrationv1.Diagnostic_DIAGNOSTIC_INVALID_UTF8,
			FailureKind: integrationv1.FailureKind_FAILURE_KIND_VALIDATION,
		}
	}
	return nil
}
