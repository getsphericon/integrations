// Package executor runs the adapters of the providers: embedded in a Registry, and behind gRPC by RegisterServer
// and NewRemote.
package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor/internal/manifest"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const sendTimeout = 15 * time.Second

var errExecutorOperation = errors.New("executor operation failed")

var _ integrations.Executor = (*Registry)(nil)

// Registry executes explicitly registered providers in-process. Its catalog
// contains only static metadata.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]integrations.Provider
	telemetry providerTelemetry
}

func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]integrations.Provider), telemetry: newProviderTelemetry()}
}

func (r *Registry) Register(provider integrations.Provider) error {
	if err := manifest.Check(provider.Manifest); err != nil {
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
func validateDeclarations(provider integrations.Provider) error {
	if err := manifest.CheckDeclarations(provider.Manifest); err != nil {
		return err
	}
	var differences []error
	for _, op := range operations {
		differences = append(differences, op.validate(provider))
	}
	return errors.Join(differences...)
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
