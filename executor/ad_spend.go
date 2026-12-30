package executor

import (
	"context"
	"regexp"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

var readAdSpend = operation[integrations.AdSpendReader, *v1.ReadAdSpendRequest, *v1.ReadAdSpendResponse]{
	name: "ReadAdSpend", timeout: integrations.ReadTimeout,
	of:     func(p integrations.Provider) integrations.AdSpendReader { return p.AdSpend },
	method: integrations.AdSpendReader.ReadAdSpend, rpc: v1.ExecutorV6ServiceClient.ReadAdSpend,
	declared: func(manifest *v1.ProviderManifest) bool { return manifest.GetAdSpend() != nil },
	refuse:   withIssue(func(issue *v1.Issue) *v1.ReadAdSpendResponse { return &v1.ReadAdSpendResponse{Issue: issue} }),
	check: invalidUnless(func(req *v1.ReadAdSpendRequest) bool {
		// Dates of this form sort as text.
		return req.GetAccountId() != "" && validDay(req.GetFirstDay()) && validDay(req.GetLastDay()) &&
			req.GetFirstDay() <= req.GetLastDay() && len(req.GetCheckpoint()) <= 8192
	}),
	sound: validAdSpend,
}

func (r *Registry) ReadAdSpend(ctx context.Context, req *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	return readAdSpend.run(ctx, r, req)
}

func (r *remote) ReadAdSpend(ctx context.Context, req *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	return readAdSpend.call(ctx, r, req)
}

func (s *server) ReadAdSpend(ctx context.Context, req *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	return readAdSpend.serve(ctx, s.executor, req)
}

func validDay(day string) bool {
	_, err := time.Parse(time.DateOnly, day)
	return err == nil
}

// spentAmount is what a table of a Warehouse feed holds too.
var spentAmount = regexp.MustCompile(`^[0-9]{1,29}(\.[0-9]{1,9})?$`)

func validAdSpend(response *v1.ReadAdSpendResponse) bool {
	if proto.Size(response) > 2<<20 || len(response.GetCheckpoint()) > 8192 {
		return false
	}
	if response.GetIssue() != nil {
		return len(response.GetRows()) == 0
	}
	if !response.GetComplete() && len(response.GetCheckpoint()) == 0 {
		return false
	}
	type key struct{ campaign, day string }
	seen := make(map[key]bool, len(response.GetRows()))
	for _, row := range response.GetRows() {
		at := key{row.GetCampaignId(), row.GetDay()}
		if at.campaign == "" || seen[at] || !validDay(at.day) || !currencyCode.MatchString(row.GetCurrency()) ||
			!spentAmount.MatchString(row.GetSpend()) || row.GetImpressions() < 0 || row.GetClicks() < 0 {
			return false
		}
		seen[at] = true
	}
	return true
}
