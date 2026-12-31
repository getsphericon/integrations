package executor_test

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// contractProvider answers every data operation with what a test gives it.
type contractProvider struct {
	manifest  *v1.ProviderManifest
	callback  *v1.VerifyCallbackResponse
	page      *v1.ReadImportPageResponse
	resolved  *v1.ResolveNotificationResponse
	forwarded *v1.NormalizeEventSourceResponse
	headers   *[]string
}

func (p contractProvider) provider() integrations.Provider {
	if p.manifest.GetDataSource().GetReceiveEvents().GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED {
		return integrations.Provider{Manifest: p.manifest, EventSource: p, Connection: p}
	}
	return integrations.Provider{Manifest: p.manifest, Callbacks: p, ImportStreams: p, Notifications: p, Connection: p}
}

func (contractProvider) SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return nil, nil
}

func (contractProvider) CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return &v1.CheckConnectionResponse{}, nil
}

func (p contractProvider) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if p.headers != nil {
		for _, header := range req.GetHeaders() {
			*p.headers = append(*p.headers, header.GetName())
		}
	}
	return p.callback, nil
}

func (p contractProvider) ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return p.page, nil
}

func (p contractProvider) ResolveNotification(context.Context, *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	return p.resolved, nil
}

func (p contractProvider) NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	return p.forwarded, nil
}

// uncheckedExecutor answers with what the methods of a provider return, and looks at none of it.
type uncheckedExecutor struct {
	contractProvider
	nothingElse
}

// nothingElse is a level below, so that the methods of the provider come before those of the Registry.
type nothingElse struct{ *executor.Registry }

func (e uncheckedExecutor) ListProviders(context.Context) ([]*v1.ProviderManifest, error) {
	return []*v1.ProviderManifest{e.manifest}, nil
}

func contractManifest(mode v1.EventReceptionMode) *v1.ProviderManifest {
	manifest := &v1.ProviderManifest{
		ProviderId: "contract", DisplayName: "Contract", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{Mode: mode}},
	}
	if mode == v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT {
		manifest.AccountSchemaJson = `{}`
		manifest.DataSource.ReceiveEvents.NotificationReferences = true
		manifest.DataSource.ImportStreams = []*v1.ImportStream{
			{Id: "orders", DisplayName: "Orders", SyncModes: []string{"backfill"}, Reader: v1.ImportReader_IMPORT_READER_ORDERS},
		}
	}
	return manifest
}

// contractExecutors are the registry, a client of it, and a client of an executor that checks
// nothing itself, so that the client's own check is what answers.
func contractExecutors(t *testing.T, provider contractProvider) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(provider.provider()); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry), "unchecked server": served(t, uncheckedExecutor{provider, nothingElse{executor.NewRegistry()}}),
	}
}

// served is a client of a server that runs an executor which may check nothing.
func served(t *testing.T, behind integrations.Executor) integrations.Executor {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer()
	executor.RegisterServer(server, behind)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///unchecked", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return executor.NewRemote(conn)
}

// A manifest that reaches the caller from a server is held to what Register holds it to.
func TestARemoteManifestIsChecked(t *testing.T) {
	for name, spoil := range map[string]func(*v1.ProviderManifest){
		"a refused header": func(m *v1.ProviderManifest) { m.RequestHeaders = []string{"Cookie"} },
		"a bad category":   func(m *v1.ProviderManifest) { m.Categories = []*v1.Category{{Id: "crm"}} },
		"no name":          func(m *v1.ProviderManifest) { m.DisplayName = "" },
	} {
		provider := contractProvider{manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)}
		executors := contractExecutors(t, provider)
		if _, err := executors["unchecked server"].ListProviders(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The server reads the manifest when asked.
		spoil(provider.manifest)
		if _, err := executors["unchecked server"].ListProviders(t.Context()); err == nil {
			t.Errorf("listed a manifest with %s", name)
		}
	}
}

func TestOrdersAndSkippedRecordsAreChecked(t *testing.T) {
	whole := func() *v1.Order {
		return &v1.Order{
			UpdatedAt: "2026-01-01T00:00:00Z",
			Lines:     []*v1.OrderLine{{Quantity: "0.5"}},
			Refunds:   []*v1.OrderRefund{{ExternalId: "r1", Total: "1.00"}},
		}
	}
	for name, spoil := range map[string]func(*v1.Order){
		"":                     func(*v1.Order) {},
		"no updated_at":        func(o *v1.Order) { o.UpdatedAt = "" },
		"unreadable time":      func(o *v1.Order) { o.UpdatedAt = "yesterday" },
		"zero quantity":        func(o *v1.Order) { o.Lines[0].Quantity = "0.0" },
		"negative quantity":    func(o *v1.Order) { o.Lines[0].Quantity = "-1" },
		"no quantity":          func(o *v1.Order) { o.Lines[0].Quantity = "" },
		"refund without id":    func(o *v1.Order) { o.Refunds[0].ExternalId = "" },
		"refund of nothing":    func(o *v1.Order) { o.Refunds[0].Total = "0" },
		"refund with no total": func(o *v1.Order) { o.Refunds[0].Total = "" },
	} {
		order := whole()
		spoil(order)
		result := &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}}
		refused := name != ""
		direct := contractProvider{
			manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT),
			callback: &v1.VerifyCallbackResponse{Result: &v1.VerifyCallbackResponse_BusinessEvents{
				BusinessEvents: &v1.BusinessEvents{Operations: []*v1.EventSourceResult{result}},
			}},
			page: &v1.ReadImportPageResponse{Operations: []*v1.ImportOperation{{Effect: &v1.ImportOperation_Event{Event: result}}}},
			resolved: &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
				Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{result}},
			}},
		}
		for mode, executor := range contractExecutors(t, direct) {
			_, callbackErr := executor.VerifyCallback(t.Context(), contractCallback())
			_, pageErr := executor.ReadImportPage(t.Context(), contractRead())
			_, resolveErr := executor.ResolveNotification(t.Context(), contractResolve(nil))
			for operation, err := range map[string]error{"callback": callbackErr, "import": pageErr, "resolve": resolveErr} {
				if (err != nil) != refused {
					t.Errorf("%s, %s %s: %v", name, mode, operation, err)
				}
			}
		}
		forwarded := contractProvider{
			manifest:  contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED),
			forwarded: &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{result}},
		}
		for mode, executor := range contractExecutors(t, forwarded) {
			_, err := executor.NormalizeEventSource(t.Context(),
				&v1.NormalizeEventSourceRequest{ProviderId: "contract", SettingsVersion: 1})
			if (err != nil) != refused {
				t.Errorf("%s, %s normalize: %v", name, mode, err)
			}
		}
	}

	for reason, refused := range map[v1.SkippedRecordReason]bool{
		v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNSPECIFIED: true,
		v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID:     false,
	} {
		provider := contractProvider{
			manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT),
			page: &v1.ReadImportPageResponse{Operations: []*v1.ImportOperation{
				{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{Reason: reason}}},
			}},
		}
		for mode, executor := range contractExecutors(t, provider) {
			if _, err := executor.ReadImportPage(t.Context(), contractRead()); (err != nil) != refused {
				t.Errorf("skipped %v, %s: %v", reason, mode, err)
			}
		}
	}
}

func TestNotificationFactsAreBounded(t *testing.T) {
	for size, refused := range map[int]bool{integrations.MaxNotificationFactsBytes: false, integrations.MaxNotificationFactsBytes + 1: true} {
		reference := &v1.NotificationReference{Kind: "order", Id: "1", DeliveryId: "d1", Facts: make([]byte, size)}
		provider := contractProvider{
			manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT),
			callback: &v1.VerifyCallbackResponse{Result: &v1.VerifyCallbackResponse_BusinessEvents{
				BusinessEvents: &v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{reference}},
			}},
			resolved: &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
				Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
			}},
		}
		for mode, executor := range contractExecutors(t, provider) {
			_, callbackErr := executor.VerifyCallback(t.Context(), contractCallback())
			// Settings beside the largest reference still fit the request.
			_, resolveErr := executor.ResolveNotification(t.Context(), contractResolve(reference))
			if (callbackErr != nil) != refused || (resolveErr != nil) != refused {
				t.Errorf("%d bytes, %s: %v, %v", size, mode, callbackErr, resolveErr)
			}
		}
	}
}

func contractCallback() *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{Account: &v1.Account{ProviderId: "contract", SettingsVersion: 1}}
}

func contractRead() *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{Account: &v1.Account{ProviderId: "contract", SettingsVersion: 1, Id: "a", Access: integrations.ByCredentials(nil)}, StreamId: "orders", SyncMode: "backfill"}
}

// contractResolve asks for a reference, a small one when none is given, beside 20 KiB of settings.
func contractResolve(reference *v1.NotificationReference) *v1.ResolveNotificationRequest {
	if reference == nil {
		reference = &v1.NotificationReference{Kind: "order", Id: "1", DeliveryId: "d1"}
	}
	return &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: "contract", SettingsVersion: 1, Id: "a", Access: integrations.ByCredentials(map[string]string{"key": strings.Repeat("k", 20<<10)})}, Reference: reference,
	}
}

func TestAnAdapterSeesOnlyTheHeadersItDeclares(t *testing.T) {
	var seen []string
	manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)
	manifest.RequestHeaders = []string{"X-Signature", "Authorization"}
	provider := contractProvider{manifest: manifest, callback: &v1.VerifyCallbackResponse{}, headers: &seen}
	registry := executor.NewRegistry()
	if err := registry.Register(provider.provider()); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)} {
		seen = nil
		request := contractCallback()
		for _, name := range []string{"x-signature", "content-type", "Cookie", "X-Other", "authorization"} {
			request.Headers = append(request.Headers, &v1.CallbackHeader{Name: name})
		}
		if _, err := executor.VerifyCallback(t.Context(), request); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(seen, " "); got != "x-signature content-type authorization" || len(request.GetHeaders()) != 5 {
			t.Errorf("%s: adapter saw %q of %d", mode, got, len(request.GetHeaders()))
		}
	}
}

func TestRegistrationRefusesHeadersAndCategories(t *testing.T) {
	for _, headers := range [][]string{
		{"Cookie"}, {"cookie"}, {"Proxy-Authorization"}, {"Forwarded"}, {"X-Forwarded-For"}, {"x-forwarded-proto"},
		{"X-Real-IP"}, {"True-Client-IP"}, {"CF-Connecting-IP"}, {"X-Client-IP"}, {"X-Original-Forwarded-For"}, {"Set-Cookie"},
		{"X-Amzn-Oidc-Data"}, {""}, {"X Signature"}, {"X-Signature:"}, {"X-Signature", "x-signature"},
	} {
		manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)
		manifest.RequestHeaders = headers
		if err := executor.NewRegistry().Register(contractProvider{manifest: manifest}.provider()); err == nil {
			t.Errorf("registered headers %q", headers)
		}
	}
	for name, categories := range map[string][]*v1.Category{
		"no id":    {{Title: "CRM"}},
		"bad id":   {{Id: "C R M", Title: "CRM"}},
		"no title": {{Id: "crm", Title: " "}},
		"repeated": {integrations.CategoryCRM(), {Id: "crm", Title: "Customers"}},
	} {
		manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)
		manifest.Categories = categories
		if err := executor.NewRegistry().Register(contractProvider{manifest: manifest}.provider()); err == nil {
			t.Errorf("registered a category with %s", name)
		}
	}
	manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)
	manifest.RequestHeaders = []string{"Authorization"}
	manifest.Categories = []*v1.Category{integrations.CategoryCRM(), {Id: "loyalty", Title: "Loyalty"}}
	if err := executor.NewRegistry().Register(contractProvider{manifest: manifest}.provider()); err != nil {
		t.Fatal(err)
	}
}
