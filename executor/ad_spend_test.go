package executor_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func spendRequest() *v1.ReadAdSpendRequest {
	return &v1.ReadAdSpendRequest{
		ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, AccountId: integrationstest.AdPlatformAccount,
		Oauth:    &v1.OAuthConnection{Account: integrationstest.AdPlatformAccount, AccessToken: "fixture-ad-access"},
		FirstDay: "2026-11-01", LastDay: "2026-11-30",
	}
}

func TestTheAdPlatformKeepsTheContractOfSpend(t *testing.T) {
	integrationstest.AdSpend(t, func(_ *testing.T, service integrationstest.AdSpendService) integrationstest.AdSpendAccount {
		platform := &integrationstest.AdPlatform{}
		platform.SetSpend(service.Rows...)
		if service.Refuse != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			platform.RefuseSpend(&v1.Issue{Kind: service.Refuse})
		}
		return integrationstest.AdSpendAccount{
			Provider: platform.Provider(), Request: spendRequest(), Hold: func(rows []*v1.AdSpendRow) { platform.SetSpend(rows...) },
		}
	})
}

func TestTheSameDaysReadAgainGiveThePresentFigures(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	for mode, executor := range operationExecutors(t, platform.Provider()) {
		for _, spend := range []string{"10.10", "9.95"} {
			platform.SetSpend(&v1.AdSpendRow{CampaignId: "7", Day: "2026-11-02", Currency: "EUR", Spend: spend})
			page, err := executor.ReadAdSpend(t.Context(), spendRequest())
			if err != nil || !page.GetComplete() || len(page.GetRows()) != 1 || page.GetRows()[0].GetSpend() != spend {
				t.Errorf("%s: read %v, %v, want %s", mode, page, err, spend)
			}
		}
	}
}

func TestFiguresThatThePlatformDoesNotTellAreNotZero(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	platform.SetSpend(
		&v1.AdSpendRow{CampaignId: "7", Day: "2026-11-02", Currency: "EUR", Spend: "1", Impressions: proto.Int64(0), Clicks: proto.Int64(0)},
		&v1.AdSpendRow{CampaignId: "8", Day: "2026-11-02", Currency: "EUR", Spend: "1"})
	for mode, executor := range operationExecutors(t, platform.Provider()) {
		page, err := executor.ReadAdSpend(t.Context(), spendRequest())
		if err != nil || len(page.GetRows()) != 2 {
			t.Fatalf("%s: %v, %v", mode, page, err)
		}
		if none, unknown := page.GetRows()[0], page.GetRows()[1]; none.Impressions == nil || none.Clicks == nil || unknown.Impressions != nil || unknown.Clicks != nil {
			t.Errorf("%s: %v", mode, page)
		}
	}
}

func TestAnAccountWithoutTheRightKeepsItsAudiences(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	platform.RefuseSpend(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	for mode, executor := range operationExecutors(t, platform.Provider()) {
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			ProviderId: integrationstest.AdPlatformID, SettingsVersion: 1, Oauth: spendRequest().GetOauth(),
		})
		if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetPermissions()) != 1 ||
			report.GetPermissions()[0].GetPermission() != v1.Permission_PERMISSION_AD_SPEND_READ ||
			report.GetPermissions()[0].GetAvailability() != v1.CheckState_CHECK_STATE_UNAVAILABLE {
			t.Errorf("%s: the check says %v, %v", mode, report, err)
		}
		if made, err := executor.ReplaceAdAudience(t.Context(), adTarget(mode, ""), people(3, nil)); err != nil || made.GetIssue() != nil {
			t.Errorf("%s: an audience answers %v, %v", mode, made, err)
		}
	}
}

func TestALimitOfThePlatformTellsHowLongToWait(t *testing.T) {
	platform := &integrationstest.AdPlatform{}
	platform.RefuseSpend(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED, RetryAfter: durationpb.New(time.Minute)})
	for mode, executor := range operationExecutors(t, platform.Provider()) {
		page, err := executor.ReadAdSpend(t.Context(), spendRequest())
		if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || page.GetIssue().GetRetryAfter().AsDuration() != time.Minute {
			t.Errorf("%s: %v, %v", mode, page, err)
		}
	}
}

func TestSpendIsAskedForDaysOfAnAccount(t *testing.T) {
	for mode, executor := range operationExecutors(t, (&integrationstest.AdPlatform{}).Provider()) {
		for name, test := range map[string]struct {
			change  func(*v1.ReadAdSpendRequest)
			invalid bool
		}{
			"one day":               {func(r *v1.ReadAdSpendRequest) { r.LastDay = r.GetFirstDay() }, false},
			"no account":            {func(r *v1.ReadAdSpendRequest) { r.AccountId = "" }, true},
			"no first day":          {func(r *v1.ReadAdSpendRequest) { r.FirstDay = "" }, true},
			"a moment":              {func(r *v1.ReadAdSpendRequest) { r.LastDay = "2026-11-30T00:00:00Z" }, true},
			"a day that is none":    {func(r *v1.ReadAdSpendRequest) { r.LastDay = "2026-11-31" }, true},
			"the days turned round": {func(r *v1.ReadAdSpendRequest) { r.FirstDay = "2026-12-01" }, true},
			"a long checkpoint":     {func(r *v1.ReadAdSpendRequest) { r.Checkpoint = make([]byte, 8193) }, true},
		} {
			req := spendRequest()
			test.change(req)
			page, err := executor.ReadAdSpend(t.Context(), req)
			if errors.Is(err, integrations.ErrInvalidRequest) != test.invalid || (!test.invalid && (err != nil || !page.GetComplete())) {
				t.Errorf("%s, %s: %v, %v", mode, name, page, err)
			}
		}
	}
}

// spendAnswer is an adapter that answers every read alike.
type spendAnswer struct{ page *v1.ReadAdSpendResponse }

func (a spendAnswer) ReadAdSpend(context.Context, *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	return a.page, nil
}

func TestAPageOfSpendIsChecked(t *testing.T) {
	page := func(change func(page *v1.ReadAdSpendResponse, row *v1.AdSpendRow)) *v1.ReadAdSpendResponse {
		row := &v1.AdSpendRow{CampaignId: "7", CampaignName: "Winter", Day: "2026-11-02", Currency: "EUR", Spend: "10.10", Impressions: proto.Int64(100), Clicks: proto.Int64(3)}
		page := &v1.ReadAdSpendResponse{Rows: []*v1.AdSpendRow{row}, Complete: true}
		change(page, row)
		return page
	}
	for name, test := range map[string]struct {
		change  func(page *v1.ReadAdSpendResponse, row *v1.AdSpendRow)
		refused bool
	}{
		"whole": {func(*v1.ReadAdSpendResponse, *v1.AdSpendRow) {}, false},
		"nothing spent": {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) {
			r.Spend, r.Impressions, r.Clicks = "0", proto.Int64(0), proto.Int64(0)
		}, false},
		"no name":                {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.CampaignName = "" }, false},
		"no campaign":            {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.CampaignId = "" }, true},
		"no day":                 {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Day = "" }, true},
		"no currency":            {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Currency = "" }, true},
		"no spend":               {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Spend = "" }, true},
		"a negative spend":       {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Spend = "-1" }, true},
		"an exponent":            {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Spend = "1e3" }, true},
		"negative clicks":        {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Clicks = proto.Int64(-1) }, true},
		"negative impressions":   {func(_ *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { r.Impressions = proto.Int64(-1) }, true},
		"a campaign's day twice": {func(p *v1.ReadAdSpendResponse, r *v1.AdSpendRow) { p.Rows = append(p.Rows, r) }, true},
		"no way to go on":        {func(p *v1.ReadAdSpendResponse, _ *v1.AdSpendRow) { p.Complete = false }, true},
		"rows beside an issue": {func(p *v1.ReadAdSpendResponse, _ *v1.AdSpendRow) {
			p.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		}, true},
	} {
		provider := (&integrationstest.AdPlatform{}).Provider()
		provider.AdSpend = spendAnswer{page(test.change)}
		for mode, executor := range operationExecutors(t, provider) {
			if _, err := executor.ReadAdSpend(t.Context(), spendRequest()); (err != nil) != test.refused {
				t.Errorf("%s, %s: %v", mode, name, err)
			}
		}
	}
}

func TestSpendIsDeclaredWithItsRightAndItsReader(t *testing.T) {
	for name, spoil := range map[string]func(*integrations.Provider){
		"no reader":     func(p *integrations.Provider) { p.AdSpend = nil },
		"no definition": func(p *integrations.Provider) { p.Manifest.AdSpend = nil },
		"no right":      func(p *integrations.Provider) { p.Manifest.AdSpend.Permission = "" },
		"no check":      func(p *integrations.Provider) { p.Connection = nil },
		"no account": func(p *integrations.Provider) {
			p.Manifest.AccountSchemaJson, p.Manifest.Oauth, p.OAuth = "", nil, nil
			p.Manifest.AdAudiences, p.AdAudiences = nil, nil
		},
	} {
		provider := (&integrationstest.AdPlatform{}).Provider()
		spoil(&provider)
		if err := executor.NewRegistry().Register(provider); err == nil {
			t.Errorf("registered with %s", name)
		}
	}

	// A platform may tell its spend and keep no audiences.
	provider := (&integrationstest.AdPlatform{}).Provider()
	provider.Manifest.AdAudiences, provider.AdAudiences = nil, nil
	for mode, executor := range operationExecutors(t, provider) {
		manifests, err := executor.ListProviders(t.Context())
		if err != nil || manifests[0].GetAdSpend().GetHistoryDays() != integrationstest.AdPlatformHistoryDays ||
			manifests[0].GetAdSpend().GetPermission() != integrationstest.AdPlatformSpendPermission {
			t.Errorf("%s: %v, %v", mode, manifests, err)
		}
	}
}

func TestAPlatformWithoutSpendAnswersAsUnsupported(t *testing.T) {
	provider := (&integrationstest.AdPlatform{}).Provider()
	provider.Manifest.AdSpend, provider.AdSpend = nil, nil
	for mode, executor := range operationExecutors(t, provider) {
		page, err := executor.ReadAdSpend(t.Context(), spendRequest())
		if err != nil || page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("%s: %v, %v", mode, page, err)
		}
	}
}
