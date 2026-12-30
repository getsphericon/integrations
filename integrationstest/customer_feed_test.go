package integrationstest_test

import (
	"bytes"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

func TestCustomerFeedResume(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(integrationstest.CustomerFeed{}.Provider()); err != nil {
		t.Fatal(err)
	}
	for name, executor := range map[string]integrations.Executor{
		"embedded": registry, "remote": integrationstest.Remote(t, registry),
	} {
		t.Run(name, func(t *testing.T) {
			req := &v1.ReadImportPageRequest{
				Account: &v1.Account{
					ProviderId: "fixture-customer-feed", SettingsVersion: 1, Id: "team-42",
					Access: integrations.ByCredentials(map[string]string{"team": "example-team", "apiKey": "fixture-key"}),
				},
				StreamId: "people", SyncMode: "backfill", Parameters: map[string]string{"group": "members"},
			}
			first, err := executor.ReadImportPage(t.Context(), req)
			if err != nil || first.GetComplete() || !bytes.Equal(first.GetCheckpoint(), []byte{0, 0xff, 42}) ||
				len(first.GetOperations()) != 1 || first.GetOperations()[0].GetCustomer().GetExternalId() != "person-1" {
				t.Fatalf("first page: %v, %v", first, err)
			}
			req.Checkpoint = first.GetCheckpoint()
			last, err := executor.ReadImportPage(t.Context(), req)
			if err != nil || !last.GetComplete() || len(last.GetOperations()) != 1 ||
				last.GetOperations()[0].GetCustomer().GetExternalId() != "person-2" {
				t.Fatalf("resumed page: %v, %v", last, err)
			}
			req.SyncMode = "unsupported"
			refused, err := executor.ReadImportPage(t.Context(), req)
			if err != nil || refused.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Fatalf("undeclared mode: %v, %v", refused, err)
			}
		})
	}
}
