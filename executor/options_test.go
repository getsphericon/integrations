package executor_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
)

type resourceFixture struct{}

func (f resourceFixture) provider() integrations.Provider {
	return integrations.Provider{Manifest: f.manifest(), Options: f}
}

func (resourceFixture) manifest() *integrationv1.ProviderManifest {
	return &integrationv1.ProviderManifest{ProviderId: "example", DisplayName: "Example", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &integrationv1.DataSourceDefinition{}}
}

func (resourceFixture) ListOptions(_ context.Context, req *integrationv1.ListOptionsRequest) (*integrationv1.ListOptionsResponse, error) {
	if req.GetAccount().GetCredentials().GetValues()["apiKey"] != "account-a" || req.GetDependencies()["region"] != "north" || req.GetSource() != "senders" {
		return &integrationv1.ListOptionsResponse{}, nil
	}
	if req.GetSearch() == "offline" {
		return nil, fmt.Errorf("private account failure")
	}
	if req.GetSelectedValue() == "second" || req.GetPageToken() == "next" {
		return &integrationv1.ListOptionsResponse{Options: []*integrationv1.ResourceOption{{Value: "second", Label: "Second sender"}}}, nil
	}
	if req.GetSelectedValue() != "" || req.GetSearch() != "First" {
		return &integrationv1.ListOptionsResponse{}, nil
	}
	return &integrationv1.ListOptionsResponse{
		Options: []*integrationv1.ResourceOption{{Value: "first", Label: "First sender"}}, NextPageToken: "next",
	}, nil
}

func TestListOptionsUsesAccountDependenciesSearchAndPageAcrossExecutors(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(resourceFixture{}.provider()); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []struct {
		mode string
		exec integrations.Executor
	}{{"embedded", registry}, {"grpc", integrationstest.Remote(t, registry)}} {
		t.Run(executor.mode, func(t *testing.T) {
			req := &integrationv1.ListOptionsRequest{Account: &integrationv1.Account{ProviderId: "example", SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"apiKey": "account-a"})}, Source: "senders",
				Dependencies: map[string]string{"region": "north"}, Search: "First"}
			page, err := executor.exec.ListOptions(t.Context(), req)
			if err != nil || len(page.GetOptions()) != 1 || page.GetOptions()[0].GetLabel() != "First sender" || page.GetNextPageToken() != "next" {
				t.Fatalf("expected first page, got %v, %v", page, err)
			}
			req.PageToken = page.GetNextPageToken()
			page, err = executor.exec.ListOptions(t.Context(), req)
			if err != nil || len(page.GetOptions()) != 1 || page.GetOptions()[0].GetValue() != "second" {
				t.Fatalf("expected second page, got %v, %v", page, err)
			}
			req.PageToken, req.Search, req.SelectedValue = "", "", "second"
			page, err = executor.exec.ListOptions(t.Context(), req)
			if err != nil || len(page.GetOptions()) != 1 || page.GetOptions()[0].GetValue() != "second" {
				t.Fatalf("expected exact authorized option, got %v, %v", page, err)
			}
			req.Dependencies["region"] = "south"
			if page, err := executor.exec.ListOptions(t.Context(), req); err != nil || len(page.GetOptions()) != 0 {
				t.Fatalf("expected no options for changed dependency, got %v, %v", page, err)
			}
		})
	}
}
