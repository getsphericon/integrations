package integrationstest

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// LifecycleSupportDesk offers signed callbacks, managed topics and historical event streams
// under one authorized account. The narrower fixtures exercise each section independently.
type LifecycleSupportDesk struct {
	ManagedSupportDesk
	HistorySupportDesk
	interruptHistory atomic.Bool
	callbackOffline  atomic.Bool
}

func (d *LifecycleSupportDesk) Provider() integrations.Provider {
	return integrations.Provider{Manifest: d.Manifest(), Callbacks: d, ImportStreams: d, Topics: d, Notifications: d, Connection: d}
}

func (d *LifecycleSupportDesk) Manifest() *v1.ProviderManifest {
	manifest := d.ManagedSupportDesk.Manifest()
	manifest.DataSource.ImportStreams = d.HistorySupportDesk.Manifest().GetDataSource().GetImportStreams()
	return manifest
}

func (d *LifecycleSupportDesk) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return d.ManagedSupportDesk.CheckConnection(ctx, req)
}

func (d *LifecycleSupportDesk) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if d.callbackOffline.Load() {
		return nil, errors.New("support desk callback verification is temporarily unavailable")
	}
	return d.ManagedSupportDesk.VerifyCallback(ctx, req)
}

func (d *LifecycleSupportDesk) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	if d.interruptHistory.Swap(false) {
		return nil, errors.New("support desk history is temporarily unavailable")
	}
	return d.HistorySupportDesk.ReadImportPage(ctx, req)
}

// InterruptNextHistoryRead simulates an interrupted import after any successfully read pages.
func (d *LifecycleSupportDesk) InterruptNextHistoryRead() {
	d.interruptHistory.Store(true)
}

// SetCallbackAvailable simulates an executor outage without removing the registered topic.
func (d *LifecycleSupportDesk) SetCallbackAvailable(available bool) {
	d.callbackOffline.Store(!available)
}
