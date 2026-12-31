package googleads_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
)

const (
	search = "/v26/customers/" + customer + "/googleAds:search"
	// selected begins every query for the figures.
	selected = "SELECT campaign.id, campaign.name, customer.currency_code, segments.date, " +
		"metrics.cost_micros, metrics.impressions, metrics.clicks FROM campaign WHERE "

	available   = v1.CheckState_CHECK_STATE_AVAILABLE
	unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
	unknown     = v1.CheckState_CHECK_STATE_UNKNOWN
)

var (
	rangeQuery = regexp.MustCompile(`^segments\.date BETWEEN '(\S+)' AND '(\S+)' ORDER BY segments\.date, campaign\.id LIMIT ([0-9]+)$`)
	dayQuery   = regexp.MustCompile(`^segments\.date = '(\S+)' AND campaign\.id > ([0-9]+) ORDER BY campaign\.id LIMIT ([0-9]+)$`)
)

// adsAPI is what the Google Ads API of the stand-in holds and how it answers.
type adsAPI struct {
	rows []*v1.AdSpendRow
	// status refuses every query with body, lost loses the connection, hang answers nothing until the request
	// ends, and raw answers a query with this text.
	status int
	body   string
	lost   bool
	hang   bool
	raw    string
	// login is the manager the queries have to name.
	login   string
	queries []string
}

// report answers a query as Google Ads does for the filters, the order and the limit the adapter uses.
func (g *google) report(req *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	if req.Method != http.MethodPost || req.URL.Path != search {
		g.t.Errorf("a request %s %s", req.Method, req.URL.Path)
		return answer(http.StatusTeapot, "")
	}
	if req.Header.Get("Authorization") != "Bearer example-token" {
		g.t.Errorf("a query with %q", req.Header.Get("Authorization"))
	}
	if req.Header.Get("login-customer-id") != g.ads.login || req.Header.Get("developer-token") != "" {
		g.t.Errorf("a query with the headers %v", req.Header)
	}
	query, _ := g.decode(req)["query"].(string)
	g.ads.queries = append(g.ads.queries, query)
	switch {
	case g.ads.hang:
		<-req.Context().Done()
		return nil, req.Context().Err()
	case g.ads.lost:
		return nil, errors.New("connection reset " + echo)
	case g.ads.status != 0:
		return answer(g.ads.status, g.ads.body)
	case g.ads.raw != "":
		return answer(http.StatusOK, g.ads.raw)
	}
	var keep func(*v1.AdSpendRow) bool
	limit := 1
	if _, where, found := strings.Cut(query, " FROM campaign WHERE "); found && where != "segments.date DURING TODAY LIMIT 1" {
		if m := rangeQuery.FindStringSubmatch(where); m != nil && strings.HasPrefix(query, selected) {
			keep = func(row *v1.AdSpendRow) bool { return row.GetDay() >= m[1] && row.GetDay() <= m[2] }
			limit, _ = strconv.Atoi(m[3])
		} else if m := dayQuery.FindStringSubmatch(where); m != nil && strings.HasPrefix(query, selected) {
			after, _ := strconv.Atoi(m[2])
			keep = func(row *v1.AdSpendRow) bool { return row.GetDay() == m[1] && number(row) > after }
			limit, _ = strconv.Atoi(m[3])
		} else {
			g.t.Errorf("an unknown query: %s", query)
		}
	}
	rows := slices.Clone(g.ads.rows)
	slices.SortFunc(rows, func(a, b *v1.AdSpendRow) int {
		return cmp.Or(cmp.Compare(a.GetDay(), b.GetDay()), cmp.Compare(number(a), number(b)))
	})
	var found []any
	for _, row := range rows {
		if keep != nil && keep(row) && len(found) < limit {
			found = append(found, resultOf(row))
		}
	}
	page := map[string]any{"fieldMask": "campaign.id,metrics.costMicros"}
	if found != nil {
		page["results"] = found
	}
	body, _ := json.Marshal(page)
	return answer(http.StatusOK, string(body))
}

func number(row *v1.AdSpendRow) int {
	id, _ := strconv.Atoi(row.GetCampaignId())
	return id
}

// resultOf writes a row as the API does: 64-bit numbers as strings, the cost in millionths.
func resultOf(row *v1.AdSpendRow) map[string]any {
	metrics := map[string]any{"costMicros": decimal.RequireFromString(row.GetSpend()).Shift(6).String()}
	if row.Impressions != nil {
		metrics["impressions"] = strconv.FormatInt(row.GetImpressions(), 10)
	}
	if row.Clicks != nil {
		metrics["clicks"] = strconv.FormatInt(row.GetClicks(), 10)
	}
	return map[string]any{
		"campaign": map[string]any{
			"resourceName": "customers/" + customer + "/campaigns/" + row.GetCampaignId(), "id": row.GetCampaignId(), "name": row.GetCampaignName(),
		},
		"customer": map[string]any{"currencyCode": row.GetCurrency()},
		"segments": map[string]any{"date": row.GetDay()},
		"metrics":  metrics,
	}
}

func spent(campaign int, day, spend string) *v1.AdSpendRow {
	return &v1.AdSpendRow{
		CampaignId: strconv.Itoa(campaign), CampaignName: fmt.Sprintf("Campaign %d", campaign), Day: day, Currency: "USD", Spend: spend,
		Impressions: proto.Int64(10), Clicks: proto.Int64(1),
	}
}

func spendRequest(settings map[string]string, first, last string) *v1.ReadAdSpendRequest {
	return &v1.ReadAdSpendRequest{
		Account:  &v1.Account{ProviderId: googleads.ID, SettingsVersion: googleads.SettingsVersion, Id: customer, Access: integrations.ByCredentials(settings)},
		FirstDay: first, LastDay: last,
	}
}

func (a *audiences) spend(first, last string, checkpoint []byte) *v1.ReadAdSpendResponse {
	a.t.Helper()
	defer a.google.asks(spendScope)()
	req := spendRequest(a.settings, first, last)
	req.Checkpoint = checkpoint
	response, err := a.executor.ReadAdSpend(a.t.Context(), req)
	if err != nil {
		a.t.Fatal(err)
	}
	return response
}

func TestSpendKeepsTheContract(t *testing.T) {
	integrationstest.AdSpend(t, func(t *testing.T, service integrationstest.AdSpendService) integrationstest.AdSpendAccount {
		g := newGoogle(t)
		g.scope, g.ads.rows = spendScope, service.Rows
		if status, ok := map[v1.IssueKind]int{throttled: 429, denied: 403, down: 503}[service.Refuse]; ok {
			g.ads.status = status
		}
		return integrationstest.AdSpendAccount{
			Provider: googleads.New(&http.Client{Transport: g}),
			Request:  spendRequest(settings(), "", ""),
			Hold:     func(rows []*v1.AdSpendRow) { g.ads.rows = rows },
		}
	})
}

func TestADayLongerThanAPageIsReadCampaignByCampaign(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		const before, long, after = "2026-11-01", "2026-11-02", "2026-11-04"
		a.google.ads.rows = []*v1.AdSpendRow{spent(1, before, "1"), spent(1, after, "1")}
		for campaign := 1; campaign <= 2500; campaign++ {
			a.google.ads.rows = append(a.google.ads.rows, spent(campaign, long, "1"))
		}
		seen := map[string]int{}
		var checkpoints []string
		var checkpoint []byte
		for len(checkpoints) < 10 {
			page := a.spend(before, after, checkpoint)
			if page.GetIssue() != nil {
				t.Fatal(page.GetIssue())
			}
			for _, row := range page.GetRows() {
				seen[row.GetDay()+" "+row.GetCampaignId()]++
			}
			if page.GetComplete() {
				break
			}
			checkpoint = page.GetCheckpoint()
			checkpoints = append(checkpoints, string(checkpoint))
			// A campaign already read goes between two pages, and takes no other with it.
			if strings.Contains(string(checkpoint), " ") {
				read := page.GetRows()[0]
				a.google.ads.rows = slices.DeleteFunc(a.google.ads.rows, func(row *v1.AdSpendRow) bool {
					return row.GetDay() == read.GetDay() && row.GetCampaignId() == read.GetCampaignId()
				})
			}
		}
		want := []string{long, long + " 1000", long + " 2000", "2026-11-03"}
		if !slices.Equal(checkpoints, want) {
			t.Errorf("went on from %q", checkpoints)
		}
		if len(seen) != 2502 {
			t.Errorf("read %d rows", len(seen))
		}
		for row, times := range seen {
			if times != 1 {
				t.Errorf("read %s %d times", row, times)
			}
		}
	})
}

func TestTheQueryLeavesOutNoCampaignAndAsksOnlyTheNamedAccount(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		for _, login := range []string{"", manager} {
			if login != "" {
				a.settings["managerId"] = "987-654-3210"
			}
			a.google.ads.login, a.google.ads.queries = login, nil
			if page := a.spend("2026-11-01", "2026-11-30", nil); !page.GetComplete() || page.GetIssue() != nil {
				t.Errorf("answers %v", page)
			}
			// No status and no type of campaign is filtered, and no other account is asked for.
			want := selected + "segments.date BETWEEN '2026-11-01' AND '2026-11-30' ORDER BY segments.date, campaign.id LIMIT 1000"
			if !slices.Equal(a.google.ads.queries, []string{want}) {
				t.Errorf("asks %q", a.google.ads.queries)
			}
		}
	})
}

// result is one result of a query with the metrics and the currency given.
func result(currency, metrics string) string {
	return `{"fieldMask":"campaign.id","results":[{"campaign":{"id":"7"},"customer":{` + currency + `},"segments":{"date":"2026-11-02"},"metrics":{` + metrics + `}}]}`
}

func TestMicrosAreAnExactAmountOfAnyCurrency(t *testing.T) {
	for _, tc := range []struct{ currency, micros, want string }{
		{"USD", "1230000", "1.23"},
		{"USD", "10000", "0.01"},
		{"JPY", "5000000000", "5000"},
		{"KWD", "1234000", "1.234"},
		{"USD", "1", "0.000001"},
		// A day of which only impressions are left is told as zero.
		{"USD", "0", "0"},
		// No float holds these.
		{"USD", "9007199254740993", "9007199254.740993"},
		{"USD", "9223372036854775807", "9223372036854.775807"},
	} {
		g := newGoogle(t)
		g.scope, g.ads.raw = spendScope, result(`"currencyCode":"`+tc.currency+`"`, `"costMicros":"`+tc.micros+`"`)
		page, err := googleads.New(&http.Client{Transport: g}).AdSpend.ReadAdSpend(t.Context(), spendRequest(settings(), "2026-11-02", "2026-11-02"))
		// Google told no name, no impressions and no clicks, which are not zero.
		want := &v1.AdSpendRow{CampaignId: "7", Day: "2026-11-02", Currency: tc.currency, Spend: tc.want}
		if err != nil || len(page.GetRows()) != 1 || !proto.Equal(page.GetRows()[0], want) {
			t.Errorf("%s %s micros read %v, %v", tc.currency, tc.micros, page, err)
		}
	}
}

func TestAnAnswerThatCannotBeToldFailsThePage(t *testing.T) {
	const usd, cost = `"currencyCode":"USD"`, `"costMicros":"1"`
	for name, raw := range map[string]string{
		"no spend":                result(usd, `"impressions":"1"`),
		"no currency":             result("", cost),
		"a negative spend":        result(usd, `"costMicros":"-1"`),
		"a spend with a fraction": result(usd, `"costMicros":"1.5"`),
		"a spend of no number":    result(usd, `"costMicros":"`+echo+`"`),
		"negative clicks":         result(usd, cost+`,"clicks":"-1"`),
		"a day not asked for":     strings.Replace(result(usd, cost), "2026-11-02", "2026-11-03", 1),
		"no campaign":             strings.Replace(result(usd, cost), `"id":"7"`, `"name":"x"`, 1),
		"a page to follow":        `{"fieldMask":"campaign.id","nextPageToken":"more"}`,
		// Read as no rows, it would put every day to zero.
		"an answer of nothing": `{}`,
		"a page of a proxy":    "<html>" + echo,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.ads.raw = raw
				page := a.spend("2026-11-02", "2026-11-02", nil)
				if page.GetIssue().GetKind() != down || page.GetComplete() || len(page.GetRows()) != 0 || strings.Contains(page.String(), echo) {
					t.Errorf("answers %v", page)
				}
			})
		})
	}
}

// failure is a refusal as the Google Ads API words it.
func failure(code, details string) string {
	return `{"error":{"message":"` + echo + `","details":[{"@type":"type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure",` +
		`"errors":[{"errorCode":{` + code + `},"message":"` + echo + `"` + details + `}]}]}}`
}

func TestARefusalOfSpendIsNamedAndLeavesTheAudiences(t *testing.T) {
	for name, tc := range map[string]struct {
		api     adsAPI
		want    v1.IssueKind
		setting string
		wait    time.Duration
		reads   v1.CheckState
	}{
		"no access to the account": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"USER_PERMISSION_DENIED"`, "")},
			want: denied, reads: unavailable,
		},
		"a project of test access": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"CLOUD_PROJECT_NOT_APPROVED_FOR_PRODUCTION"`, "")},
			want: setup, reads: unavailable,
		},
		"the API not enabled": {
			api:  adsAPI{status: 403, body: `{"error":{"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`},
			want: setup, reads: unavailable,
		},
		"an account that is closed": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"CUSTOMER_NOT_ENABLED"`, "")},
			want: setup, reads: unavailable,
		},
		"a user of no account": {
			api:  adsAPI{status: 401, body: failure(`"authenticationError":"NOT_ADS_USER"`, "")},
			want: setup, reads: unavailable,
		},
		"a manager account": {
			api:  adsAPI{status: 400, body: failure(`"queryError":"REQUESTED_METRICS_FOR_MANAGER"`, "")},
			want: setup, setting: "customerId", reads: unavailable,
		},
		"the API disabled for the project": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"PROJECT_DISABLED"`, "")},
			want: setup, reads: unavailable,
		},
		"terms not signed": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"MISSING_TOS"`, "")},
			want: setup, reads: unavailable,
		},
		"a sign-up not finished": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"INCOMPLETE_SIGNUP"`, "")},
			want: setup, reads: unavailable,
		},
		"an organization not approved": {
			api:  adsAPI{status: 401, body: failure(`"authenticationError":"ORGANIZATION_NOT_APPROVED"`, "")},
			want: setup, reads: unavailable,
		},
		"an organization not recognized": {
			api:  adsAPI{status: 401, body: failure(`"authenticationError":"ORGANIZATION_NOT_RECOGNIZED"`, "")},
			want: setup, reads: unavailable,
		},
		"a manager ID of no account": {
			api:  adsAPI{status: 400, body: failure(`"headerError":"INVALID_LOGIN_CUSTOMER_ID"`, "")},
			want: setup, setting: "managerId", reads: unavailable,
		},
		"a manager that does not hold the account": {
			api:  adsAPI{status: 403, body: failure(`"authorizationError":"INVALID_LOGIN_CUSTOMER_ID_SERVING_CUSTOMER_ID_COMBINATION"`, "")},
			want: setup, setting: "managerId", reads: unavailable,
		},
		"a customer ID of no account": {
			api:  adsAPI{status: 401, body: failure(`"authenticationError":"CUSTOMER_NOT_FOUND"`, "")},
			want: setup, setting: "customerId", reads: unavailable,
		},
		"a token that ended": {api: adsAPI{status: 401}, want: invalid, reads: unavailable},
		"another refusal": {
			api:  adsAPI{status: 400, body: failure(`"queryError":"BAD_FIELD_NAME"`, "")},
			want: rejected, reads: unavailable,
		},
		"the quota of a day": {
			api: adsAPI{status: 429, body: failure(`"quotaError":"RESOURCE_EXHAUSTED"`,
				`,"details":{"quotaErrorDetails":{"retryDelay":"3600s"}}`)},
			want: throttled, wait: time.Hour, reads: unknown,
		},
		"too fast": {
			api:  adsAPI{status: 429, body: failure(`"quotaError":"RESOURCE_TEMPORARILY_EXHAUSTED"`, "")},
			want: throttled, reads: unknown,
		},
		"a transient error": {api: adsAPI{status: 400, body: failure(`"internalError":"TRANSIENT_ERROR"`, "")}, want: down, reads: unknown},
		"a server error":    {api: adsAPI{status: 500}, want: down, reads: unknown},
		"down":              {api: adsAPI{status: 503}, want: down, reads: unknown},
		"past its deadline": {api: adsAPI{status: 504}, want: down, reads: unknown},
		"no answer":         {api: adsAPI{lost: true}, want: down, reads: unknown},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.ads = tc.api
				page := a.spend("2026-11-02", "2026-11-03", nil)
				issue := page.GetIssue()
				if issue.GetKind() != tc.want || issue.GetSetting() != tc.setting || issue.GetRetryAfter().AsDuration() != tc.wait || page.GetComplete() {
					t.Errorf("answers %v", page)
				}
				// The connection goes on for its audiences.
				report := a.check("")
				if report.GetAccess() != available || report.GetIssue() != nil || !reads(report, tc.reads) {
					t.Errorf("a check answers %v", report)
				}
				if made := a.made(100); made.GetIssue() != nil {
					t.Errorf("a replacement answers %v", made)
				}
				if strings.Contains(page.String()+report.String(), echo) {
					t.Errorf("says %v %v", page, report)
				}
			})
		})
	}
}

func reads(report *v1.CheckConnectionResponse, want v1.CheckState) bool {
	return len(report.GetPermissions()) == 1 && report.GetPermissions()[0].GetPermission() == v1.Permission_PERMISSION_AD_SPEND_READ &&
		report.GetPermissions()[0].GetAvailability() == want
}

func TestTheCheckSaysWhetherSpendIsRead(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		if report := a.check(""); !reads(report, available) {
			t.Errorf("answers %v", report)
		}
	})
}

func TestASlowGoogleAdsDoesNotFailTheCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGoogle(t)
		g.scope, g.ads.hang = checkScope, true
		provider := googleads.New(&http.Client{Transport: g})
		report, err := provider.Connection.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: &v1.Account{Access: integrations.ByCredentials(settings())}})
		if err != nil || report.GetAccess() != available || !reads(report, unknown) {
			t.Errorf("answers %v, %v", report, err)
		}
	})
}

// delayed answers the token and the list after a while.
type delayed struct {
	*google
	by time.Duration
}

func (d delayed) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "googleads.googleapis.com" {
		time.Sleep(d.by)
	}
	return d.google.RoundTrip(req)
}

func TestACheckNearItsDeadlineKeepsWhatItKnows(t *testing.T) {
	// The executor gives a check 5 seconds. The token and the list take 3.5 of them, or nearly all.
	for _, wait := range []time.Duration{1750 * time.Millisecond, 2400 * time.Millisecond} {
		synctest.Test(t, func(t *testing.T) {
			g := newGoogle(t)
			g.scope, g.ads.hang = checkScope, true
			provider := googleads.New(&http.Client{Transport: delayed{g, wait}})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			report, err := provider.Connection.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: &v1.Account{Access: integrations.ByCredentials(settings())}})
			if err != nil || ctx.Err() != nil || report.GetAccess() != available || !reads(report, unknown) {
				t.Errorf("after %v a request answers %v, %v", wait, report, err)
			}
		})
	}
}

func TestSpendOfSettingsOrACheckpointThatCannotBeReadAsksNothing(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		for _, checkpoint := range []string{"x", "2026-11-01", "2026-11-04", "2026-11-02 x", "2026-11-02 1 OR 1", "2026-11-02 "} {
			if page := a.spend("2026-11-02", "2026-11-03", []byte(checkpoint)); page.GetIssue().GetKind() != rejected {
				t.Errorf("%q answers %v", checkpoint, page)
			}
		}
		a.google.calls, a.google.ads.queries = nil, nil
		a.settings["serviceAccountKey"] = "key"
		if page := a.spend("2026-11-02", "2026-11-03", nil); page.GetIssue().GetKind() != invalid {
			t.Errorf("answers %v", page)
		}
		if len(a.google.calls) != 0 || len(a.google.ads.queries) != 0 {
			t.Errorf("called %v %v", a.google.calls, a.google.ads.queries)
		}
	})
}
