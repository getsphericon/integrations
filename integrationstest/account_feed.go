package integrationstest

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// AccountFeed is a non-commerce Data source fixture with a credential-based account.
type AccountFeed struct{ AccountFree bool }

func (a AccountFeed) Provider() integrations.Provider {
	provider := integrations.Provider{Manifest: a.Manifest(), Callbacks: a, Options: a, Connection: a}
	if !a.AccountFree {
		provider.ImportStreams = a
	}
	return provider
}

func (a AccountFeed) Manifest() *v1.ProviderManifest {
	manifest := &v1.ProviderManifest{
		ProviderId: "fixture-account-feed", DisplayName: "Example Account Feed", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		AccountSchemaJson: `{"type":"object","additionalProperties":false,"required":["team","apiKey"],"properties":{"team":{"type":"string","title":"Team","minLength":1},"apiKey":{"type":"string","title":"API key","minLength":1,"writeOnly":true,"default":"fixture-key"},"region":{"type":"string","title":"Region","x-options":{"source":"regions","dependsOn":["team"]}}}}`,
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT},
			ImportStreams: []*v1.ImportStream{{Id: "people", DisplayName: "People", SyncModes: []string{"backfill"}, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS}},
		},
	}
	if a.AccountFree {
		manifest.ProviderId = "fixture-manual-feed"
		manifest.DisplayName = "Example Manual Feed"
		manifest.AccountSchemaJson = ""
		manifest.DataSource.ImportStreams = nil
	}
	return manifest
}

func (AccountFeed) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	account := map[string]string{"example-team": "team-42", "other-team": "team-99"}[req.GetAccount().GetCredentials().GetValues()["team"]]
	if account == "" || !accountFeedKey(req.GetAccount().GetCredentials().GetValues()["apiKey"]) {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: account,
		ImportStreams: []*v1.ResourceAccess{{Id: "people", Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}},
	}, nil
}

func (AccountFeed) VerifyCallback(context.Context, *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	return &v1.VerifyCallbackResponse{}, nil
}

func (AccountFeed) ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return &v1.ReadImportPageResponse{}, nil
}

func (AccountFeed) ListOptions(_ context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	if req.GetSource() == "regions" && accountFeedKey(req.GetAccount().GetCredentials().GetValues()["apiKey"]) &&
		req.GetDependencies()["team"] == req.GetAccount().GetCredentials().GetValues()["team"] && (req.GetSelectedValue() == "" || req.GetSelectedValue() == "north") {
		return &v1.ListOptionsResponse{Options: []*v1.ResourceOption{{Value: "north", Label: "North"}}}, nil
	}
	return &v1.ListOptionsResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, nil
}

func accountFeedKey(value string) bool {
	return value == "fixture-key" || value == "fixture-new-key"
}
