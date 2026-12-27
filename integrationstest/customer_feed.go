package integrationstest

import (
	"context"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CustomerFeed is an import-only account fixture with no order or callback operations.
type CustomerFeed struct{}

func (f CustomerFeed) Provider() integrations.Provider {
	return integrations.Provider{Manifest: f.Manifest(), ImportStreams: f, Options: f, Connection: f}
}

func (CustomerFeed) Manifest() *v1.ProviderManifest {
	base := (AccountFeed{}).Manifest()
	base.ProviderId = "fixture-customer-feed"
	base.DisplayName = "Example Customer Feed"
	base.DataSource.ReceiveEvents = nil
	base.DataSource.ImportStreams[0].ParametersSchemaJson = `{"type":"object","additionalProperties":false,"required":["group"],"properties":{"group":{"type":"string","title":"Group","enum":["members","guests"]}}}`
	return base
}

func (CustomerFeed) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	result, err := (AccountFeed{}).CheckConnection(ctx, req)
	if result.GetAccountId() == "team-42" {
		result.ImportStreams = nil
	}
	return result, err
}

func (CustomerFeed) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return (AccountFeed{}).ListOptions(ctx, req)
}

func (CustomerFeed) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	account, err := (CustomerFeed{}).CheckConnection(ctx, &v1.CheckConnectionRequest{Credentials: req.GetCredentials()})
	if err != nil || account.GetAccountId() != "team-42" || req.GetAccountId() != account.GetAccountId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, err
	}
	group := req.GetParameters()["group"]
	if len(req.GetParameters()) != 1 || (group != "members" && group != "guests") {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	out := &v1.ReadImportPageResponse{}
	record := &v1.Customer{}
	switch string(req.GetCheckpoint()) {
	case "":
		out.Checkpoint = []byte{0, 0xff, 42}
		record.ExternalId, record.Email, record.FirstName = "person-1", "reader-one@example.com", "First"
	case "\x00\xff*":
		out.Complete = true
		record.ExternalId, record.Email, record.FirstName = "person-2", "reader-two@example.com", "Second"
	default:
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	out.Operations = []*v1.ImportOperation{{Effect: &v1.ImportOperation_Customer{Customer: record}}}
	return out, nil
}
