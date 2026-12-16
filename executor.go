// Package integrations exposes the same stateless provider operations to
// embedded callers and gRPC clients.
package integrations

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const sendTimeout = 15 * time.Second

// Executor is the common entry point for discovery and delivery. A SendSMS
// error leaves acceptance unknown. The caller must not retry that message.
type Executor interface {
	ListProviders(context.Context) ([]*integrationv1.ProviderManifest, error)
	SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error)
}

// SMSProvider supplies one provider manifest and implements SMS delivery.
type SMSProvider interface {
	Manifest() *integrationv1.ProviderManifest
	SendSMS(context.Context, *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error)
}

type registration struct {
	manifest *integrationv1.ProviderManifest
	provider SMSProvider
}

// Registry executes explicitly registered providers in-process. Its catalog
// contains only static metadata.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]registration
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]registration)}
}

func (r *Registry) Register(provider SMSProvider) error {
	manifest := provider.Manifest()
	if manifest.GetProviderId() == "" || manifest.GetDisplayName() == "" || manifest.GetSettingsVersion() == 0 ||
		!slices.Contains(manifest.GetCapabilities(), integrationv1.Capability_CAPABILITY_SMS_SEND) {
		return errors.New("invalid SMS provider manifest")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := manifest.GetProviderId()
	if _, exists := r.providers[id]; exists {
		return errors.New("provider already registered")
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
	r.mu.RLock()
	provider, exists := r.providers[req.GetProviderId()]
	r.mu.RUnlock()
	if !exists {
		return &integrationv1.SendSMSResponse{
			Outcome:     integrationv1.SendOutcome_SEND_OUTCOME_REFUSED,
			Code:        "unsupported_provider",
			FailureKind: integrationv1.FailureKind_FAILURE_KIND_UNSUPPORTED,
		}, nil
	}
	return provider.provider.SendSMS(ctx, req)
}
