package executor_test

import (
	"context"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"google.golang.org/protobuf/types/known/durationpb"
)

// streamProvider declares one stream of customers as a test sets it up.
type streamProvider struct{ stream *v1.ImportStream }

func (p streamProvider) provider() integrations.Provider {
	return integrations.Provider{Manifest: p.manifest(), ImportStreams: p}
}

func (p streamProvider) manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "streams", DisplayName: "Streams", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{ImportStreams: []*v1.ImportStream{p.stream}},
	}
}

func (streamProvider) ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return &v1.ReadImportPageResponse{Complete: true}, nil
}

func customersStream(readsChanges bool, interval *durationpb.Duration) *v1.ImportStream {
	return &v1.ImportStream{
		Id: "customers", DisplayName: "Customers", SyncModes: []string{"all"}, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS,
		ReadsChanges: readsChanges, ReconcileInterval: interval,
	}
}

func TestRegistrationRefusesAnIntervalOfAStreamThatReadsNoChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		stream  *v1.ImportStream
		refused bool
	}{
		"reads changes on its interval":         {customersStream(true, durationpb.New(time.Hour)), false},
		"reads changes on the caller's":         {customersStream(true, nil), false},
		"reads no changes":                      {customersStream(false, nil), false},
		"an interval without changes":           {customersStream(false, durationpb.New(time.Hour)), true},
		"a negative interval":                   {customersStream(true, durationpb.New(-time.Hour)), true},
		"an interval of no length":              {customersStream(true, durationpb.New(0)), true},
		"an interval out of a Duration's range": {customersStream(true, &durationpb.Duration{Seconds: 1 << 60}), true},
	} {
		t.Run(name, func(t *testing.T) {
			err := executor.NewRegistry().Register(streamProvider{tc.stream}.provider())
			if (err != nil) != tc.refused {
				t.Fatalf("refused=%v, got %v", tc.refused, err)
			}
		})
	}
}

func TestOnlyAStreamThatReadsChangesIsAskedForThem(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			for _, readsChanges := range []bool{true, false} {
				registry := executor.NewRegistry()
				if err := registry.Register(streamProvider{customersStream(readsChanges, nil)}.provider()); err != nil {
					t.Fatal(err)
				}
				var reader integrations.ImportStreamReader = registry
				if mode == "grpc" {
					reader = integrationstest.Remote(t, registry)
				}
				page, err := reader.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
					Account: &v1.Account{ProviderId: "streams", SettingsVersion: 1, Id: "account", Access: integrations.ByCredentials(nil)}, StreamId: "customers", SyncMode: "all",
					Window: &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T00:00:00Z", UpdatedUntil: "2026-12-02T00:00:00Z"},
				})
				if err != nil {
					t.Fatal(err)
				}
				if page.GetComplete() != readsChanges || (page.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSUPPORTED) == readsChanges {
					t.Fatalf("reads changes=%v: complete=%v issue=%v", readsChanges, page.GetComplete(), page.GetIssue().GetKind())
				}
			}
		})
	}
}
