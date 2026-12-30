package integrations

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// AdSpendReader reads what an ad account spent by campaign and day. It keeps no state: the same days read again give
// the present figures.
type AdSpendReader interface {
	ReadAdSpend(context.Context, *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error)
}

var readAdSpend = operation[AdSpendReader, *v1.ReadAdSpendRequest, *v1.ReadAdSpendResponse]{
	name: "ReadAdSpend", timeout: importReadTimeout,
	of:     func(p Provider) AdSpendReader { return p.AdSpend },
	method: AdSpendReader.ReadAdSpend, rpc: v1.ExecutorV6ServiceClient.ReadAdSpend,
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

func validateAdSpend(manifest *v1.ProviderManifest) error {
	spend := manifest.GetAdSpend()
	switch {
	case spend == nil:
		return nil
	case manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "":
		return errors.New("ad spend requires an account that can be checked")
	case strings.TrimSpace(spend.GetPermission()) == "":
		return errors.New("ad spend names no permission that reads it")
	}
	return nil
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
