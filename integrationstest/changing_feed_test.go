package integrationstest_test

import (
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestTheChangingFeedReadsWhatChangedInAPeriod(t *testing.T) {
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			feed := &integrationstest.ChangingFeed{Interval: time.Hour}
			day := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
			feed.ChangeCustomer(&v1.Customer{ExternalId: "person-1", Email: "one@example.com"}, day)
			feed.ChangeCustomer(&v1.Customer{ExternalId: "person-2", Email: "two@example.com"}, day.Add(time.Hour))
			feed.RecordEvent("event-1", "one@example.com", "Ticket Closed", day.Add(2*time.Hour))
			registry := executor.NewRegistry()
			if err := registry.Register(feed.Provider()); err != nil {
				t.Fatal(err)
			}
			var reader integrations.ImportStreamReader = registry
			if mode == "grpc" {
				reader = integrationstest.Remote(t, registry)
			}
			read := func(stream string, window *v1.ImportReadWindow) (ids []string) {
				var checkpoint []byte
				for {
					page, err := reader.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
						Account: &v1.Account{
							ProviderId: integrationstest.ChangingFeedID, SettingsVersion: 1, Id: "team-42",
							Access: integrations.ByCredentials(map[string]string{"team": "example-team", "apiKey": "fixture-key"}),
						},
						StreamId: stream, SyncMode: "all",
						Window: window, Checkpoint: checkpoint,
					})
					if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || len(page.GetOperations()) > 1 {
						t.Fatalf("unexpected page %v %v", page, err)
					}
					for _, operation := range page.GetOperations() {
						ids = append(ids, operation.GetCustomer().GetExternalId()+operation.GetEvent().GetMessageId())
					}
					if page.GetComplete() {
						return ids
					}
					checkpoint = page.GetCheckpoint()
				}
			}
			if got := read("people", nil); len(got) != 2 {
				t.Fatalf("an import reads every customer, got %v", got)
			}
			window := &v1.ImportReadWindow{UpdatedFrom: day.Add(time.Hour).Format(time.RFC3339), UpdatedUntil: day.Add(3 * time.Hour).Format(time.RFC3339)}
			if got := read("people", window); len(got) != 1 || got[0] != "person-2" {
				t.Fatalf("expected the customer changed in the period, got %v", got)
			}
			if got := read("history", window); len(got) != 1 || got[0] != "event-1" {
				t.Fatalf("expected the event of the period, got %v", got)
			}
		})
	}
}
