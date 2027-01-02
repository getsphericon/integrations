package integrationstest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
	"google.golang.org/protobuf/proto"
)

// AdSpendService is what an advertising platform holds of one ad account.
type AdSpendService struct {
	// Rows are all the figures it has. It gives those of the days it is asked for.
	Rows []*v1.AdSpendRow
	// Refuse is why it does not tell them, UNSPECIFIED when it does.
	Refuse v1.IssueKind
}

// AdSpendAccount is an adapter whose service is an AdSpendService.
type AdSpendAccount struct {
	Provider integrations.Provider
	// Request names the account. The suite adds the days and the checkpoint.
	Request *v1.ReadAdSpendRequest
	// Hold makes the service have these rows from now on, in place of those it had.
	Hold func(rows []*v1.AdSpendRow)
}

// AdSpend holds an adapter that declares ad spend to its contract, embedded and over gRPC. The tests of every such
// adapter call it with a service of their platform that answers as service says.
func AdSpend(t *testing.T, open func(t *testing.T, service AdSpendService) AdSpendAccount) {
	t.Helper()
	const first, last = "2026-11-02", "2026-11-03"
	row := func(campaign int, day, spend string) *v1.AdSpendRow {
		return &v1.AdSpendRow{
			CampaignId: fmt.Sprint(campaign), CampaignName: fmt.Sprintf("Campaign %d", campaign), Day: day, Currency: "EUR", Spend: spend,
			Impressions: proto.Int64(int64(campaign) * 1000), Clicks: proto.Int64(int64(campaign)),
		}
	}
	// More than a page of most platforms. A float does not hold the greater amount.
	var asked, held []*v1.AdSpendRow
	for campaign := 101; campaign <= 700; campaign++ {
		asked = append(asked, row(campaign, first, "0.1"), row(campaign, last, "12345678901234567.89"))
	}
	held = append(held, row(101, "2026-11-01", "5"), row(101, "2026-11-04", "6"))
	held = append(held, asked...)

	executorOf := func(t *testing.T, mode string, account AdSpendAccount) integrations.Executor {
		t.Helper()
		registry := executor.NewRegistry()
		if err := registry.Register(account.Provider); err != nil {
			t.Fatal(err)
		}
		if mode == "remote" {
			return Remote(t, registry)
		}
		return registry
	}
	request := func(account AdSpendAccount) *v1.ReadAdSpendRequest {
		req := proto.CloneOf(account.Request)
		req.FirstDay, req.LastDay = first, last
		return req
	}
	// reads wants a read of all pages to give the rows, each once.
	reads := func(t *testing.T, mode string, want []*v1.AdSpendRow, holds ...*v1.AdSpendRow) {
		t.Helper()
		account := open(t, AdSpendService{Rows: holds})
		executor, req := executorOf(t, mode, account), request(account)
		left := lo.KeyBy(want, func(row *v1.AdSpendRow) string { return row.GetCampaignId() + " " + row.GetDay() })
		for pages := 0; ; pages++ {
			page, err := executor.ReadAdSpend(t.Context(), req)
			if err != nil || page.GetIssue() != nil || pages > len(want) {
				t.Fatalf("page %d answers %v, %v", pages, page.GetIssue(), err)
			}
			for _, row := range page.GetRows() {
				key := row.GetCampaignId() + " " + row.GetDay()
				if !sameSpend(row, left[key]) {
					t.Fatalf("read %v, want %v", row, left[key])
				}
				delete(left, key)
			}
			if page.GetComplete() {
				break
			}
			req.Checkpoint = page.GetCheckpoint()
		}
		if len(left) != 0 {
			t.Errorf("%d rows were not read", len(left))
		}
	}

	// keeps wants a read to give every row that stays while the ones it has read go and others come.
	keeps := func(t *testing.T, mode string) {
		t.Helper()
		account := open(t, AdSpendService{Rows: asked})
		executor, req := executorOf(t, mode, account), request(account)
		seen := map[string]bool{}
		for pages := 0; ; pages++ {
			page, err := executor.ReadAdSpend(t.Context(), req)
			if err != nil || page.GetIssue() != nil || pages > len(asked) {
				t.Fatalf("page %d answers %v, %v", pages, page.GetIssue(), err)
			}
			for _, row := range page.GetRows() {
				seen[row.GetCampaignId()+" "+row.GetDay()] = true
			}
			if page.GetComplete() {
				break
			}
			if pages == 0 {
				account.Hold(append(slices.DeleteFunc(slices.Clone(asked), func(row *v1.AdSpendRow) bool {
					return seen[row.GetCampaignId()+" "+row.GetDay()]
				}), row(900, first, "1")))
			}
			req.Checkpoint = page.GetCheckpoint()
		}
		for _, row := range asked {
			if !seen[row.GetCampaignId()+" "+row.GetDay()] {
				t.Fatalf("%v was there all the while and was not read", row)
			}
		}
	}

	for _, mode := range []string{"embedded", "remote"} {
		t.Run("ad spend/"+mode, func(t *testing.T) {
			reads(t, mode, asked, held...)
			// The platform corrected one figure and reports another campaign no more.
			corrected := append([]*v1.AdSpendRow{row(101, first, "0.2")}, asked[1:len(asked)-1]...)
			reads(t, mode, corrected, corrected...)
			reads(t, mode, nil)
			keeps(t, mode)

			for _, kind := range []v1.IssueKind{
				v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
			} {
				account := open(t, AdSpendService{Rows: held, Refuse: kind})
				page, err := executorOf(t, mode, account).ReadAdSpend(t.Context(), request(account))
				if err != nil || page.GetIssue().GetKind() != kind || page.GetComplete() {
					t.Errorf("a service that answers %v reads %v, %v", kind, page, err)
				}
			}
		})
	}
}

// sameSpend compares the amounts by their value: a platform may write 0.1 as 0.100000.
func sameSpend(got, want *v1.AdSpendRow) bool {
	if want == nil || !sameWarehouseValue(v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL, got.GetSpend(), want.GetSpend()) {
		return false
	}
	got = proto.CloneOf(got)
	got.Spend = want.GetSpend()
	return proto.Equal(got, want)
}
