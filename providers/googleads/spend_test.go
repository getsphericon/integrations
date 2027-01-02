package googleads_test

import (
	"cmp"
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

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/googleads"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	search = "/v26/customers/" + customer + "/googleAds:search"
	// selected begins every query for the figures, and probe is the query of a check.
	selected = "SELECT campaign.id, campaign.name, customer.currency_code, segments.date, " +
		"metrics.cost_micros, metrics.impressions, metrics.clicks FROM campaign WHERE "
	probe = "SELECT metrics.cost_micros FROM campaign WHERE segments.date DURING TODAY LIMIT 1"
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
	if req.Method != http.MethodPost || req.URL.Path != search || req.Header.Get("Authorization") != "Bearer example-token" ||
		req.Header.Get("login-customer-id") != g.ads.login || req.Header.Get("developer-token") != "" {
		return g.unexpected(req)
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
	page := object{"fieldMask": "campaign.id,metrics.costMicros"}
	// Google leaves the results out when there are none.
	if found := g.found(query); len(found) != 0 {
		page["results"] = found
	}
	return answer(http.StatusOK, jsontest.Of(page))
}

// found are the results of a query. The account spent nothing today.
func (g *google) found(query string) (found list) {
	if query == probe {
		return nil
	}
	where, known := strings.CutPrefix(query, selected)
	var keep func(*v1.AdSpendRow) bool
	limit := 0
	if m := rangeQuery.FindStringSubmatch(where); m != nil {
		keep = func(row *v1.AdSpendRow) bool { return row.GetDay() >= m[1] && row.GetDay() <= m[2] }
		limit, _ = strconv.Atoi(m[3])
	} else if m := dayQuery.FindStringSubmatch(where); m != nil {
		after, _ := strconv.Atoi(m[2])
		keep = func(row *v1.AdSpendRow) bool { return row.GetDay() == m[1] && number(row) > after }
		limit, _ = strconv.Atoi(m[3])
	}
	if !known || keep == nil {
		assert.Fail(g.t, "an unknown query", query)
		return nil
	}
	rows := slices.Clone(g.ads.rows)
	slices.SortFunc(rows, func(a, b *v1.AdSpendRow) int {
		return cmp.Or(cmp.Compare(a.GetDay(), b.GetDay()), cmp.Compare(number(a), number(b)))
	})
	for _, row := range rows {
		if keep(row) && len(found) < limit {
			found = append(found, resultOf(row))
		}
	}
	return found
}

func number(row *v1.AdSpendRow) int {
	id, _ := strconv.Atoi(row.GetCampaignId())
	return id
}

// resultOf writes a row as the API does: 64-bit numbers as strings, the cost in millionths.
func resultOf(row *v1.AdSpendRow) object {
	metrics := object{"costMicros": decimal.RequireFromString(row.GetSpend()).Shift(6).String()}
	if row.Impressions != nil {
		metrics["impressions"] = strconv.FormatInt(row.GetImpressions(), 10)
	}
	if row.Clicks != nil {
		metrics["clicks"] = strconv.FormatInt(row.GetClicks(), 10)
	}
	return object{
		"campaign": object{
			"resourceName": "customers/" + customer + "/campaigns/" + row.GetCampaignId(), "id": row.GetCampaignId(), "name": row.GetCampaignName(),
		},
		"customer": object{"currencyCode": row.GetCurrency()},
		"segments": object{"date": row.GetDay()},
		"metrics":  metrics,
	}
}

func spent(campaign int, day, spend string) *v1.AdSpendRow {
	return &v1.AdSpendRow{
		CampaignId: strconv.Itoa(campaign), CampaignName: fmt.Sprintf("Campaign %d", campaign), Day: day, Currency: "USD", Spend: spend,
		Impressions: proto.Int64(10), Clicks: proto.Int64(1),
	}
}

func (a *audiences) spend(first, last string, checkpoint []byte) *v1.ReadAdSpendResponse {
	a.t.Helper()
	defer a.google.asks(spendScope)()
	response, err := a.executor.ReadAdSpend(a.t.Context(), &v1.ReadAdSpendRequest{
		Account: a.account(a.saved), FirstDay: first, LastDay: last, Checkpoint: checkpoint,
	})
	require.NoError(a.t, err)
	return response
}

func TestSpendKeepsTheContract(t *testing.T) {
	integrationstest.AdSpend(t, func(t *testing.T, service integrationstest.AdSpendService) integrationstest.AdSpendAccount {
		a := embedded(t)
		a.google.scope, a.google.ads.rows = spendScope, service.Rows
		// No status is no refusal.
		a.google.ads.status = map[v1.IssueKind]int{throttled: 429, denied: 403, down: 503}[service.Refuse]
		return integrationstest.AdSpendAccount{
			Provider: googleads.New(&http.Client{Transport: a.google}),
			Request:  &v1.ReadAdSpendRequest{Account: a.account(customer)},
			Hold:     func(rows []*v1.AdSpendRow) { a.google.ads.rows = rows },
		}
	})
}

func TestADayLongerThanAPageIsReadCampaignByCampaign(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		const before, long, after = "2026-11-01", "2026-11-02", "2026-11-04"
		a.google.ads.rows = []*v1.AdSpendRow{spent(1, before, "1"), spent(1, after, "1")}
		want := map[string]int{before + " 1": 1, after + " 1": 1}
		for campaign := 1; campaign <= 2500; campaign++ {
			a.google.ads.rows = append(a.google.ads.rows, spent(campaign, long, "1"))
			want[fmt.Sprintf("%s %d", long, campaign)] = 1
		}
		seen := map[string]int{}
		var checkpoints []string
		var checkpoint []byte
		for len(checkpoints) < 10 {
			page := a.spend(before, after, checkpoint)
			require.Nil(t, page.GetIssue())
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
				require.NotEmpty(t, page.GetRows())
				read := page.GetRows()[0]
				a.google.ads.rows = slices.DeleteFunc(a.google.ads.rows, func(row *v1.AdSpendRow) bool {
					return row.GetDay() == read.GetDay() && row.GetCampaignId() == read.GetCampaignId()
				})
			}
		}
		assert.Equal(t, []string{long, long + " 1000", long + " 2000", "2026-11-03"}, checkpoints)
		assert.Equal(t, want, seen)
	})
}

func TestTheRestOfADayIsReadByItself(t *testing.T) {
	const day = "2026-11-02"
	eachOf(t, map[string]func(t *testing.T, a *audiences){
		"and ends the read on the last day": func(t *testing.T, a *audiences) {
			rest := spent(3, day, "1")
			a.google.ads.rows = []*v1.AdSpendRow{spent(2, day, "1"), rest}
			same(t, &v1.ReadAdSpendResponse{Rows: []*v1.AdSpendRow{rest}, Complete: true}, a.spend("2026-11-01", day, []byte(day+" 2")))
		},
		"so a row of the next day is no answer": func(t *testing.T, a *audiences) {
			a.google.ads.raw = jsontest.Edit(t, result, jsontest.Replace("/results/0/segments/date", "2026-11-03"))
			same(t, &v1.ReadAdSpendResponse{Issue: issueOf(down)}, a.spend(day, "2026-11-04", []byte(day+" 2")))
		},
	})
}

func TestTheQueryLeavesOutNoCampaignAndAsksOnlyTheNamedAccount(t *testing.T) {
	for name, tc := range map[string]struct{ typed, login string }{"an account": {"", ""}, "one of a manager": {"987-654-3210", manager}} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				if tc.typed != "" {
					a.settings["managerId"] = tc.typed
				}
				a.google.ads.login = tc.login
				same(t, &v1.ReadAdSpendResponse{Complete: true}, a.spend("2026-11-01", "2026-11-30", nil))
				// No status and no type of campaign is filtered, and no other account is asked for.
				assert.Equal(t, []string{
					selected + "segments.date BETWEEN '2026-11-01' AND '2026-11-30' ORDER BY segments.date, campaign.id LIMIT 1000",
				}, a.google.ads.queries)
			})
		})
	}
}

// result is one result of a query, of a campaign without a name, impressions and clicks.
const result = `{"fieldMask":"campaign.id","results":[{"campaign":{"id":"7"},"customer":{"currencyCode":"USD"},"segments":{"date":"2026-11-02"},"metrics":{"costMicros":"1"}}]}`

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
		t.Run(tc.currency+" "+tc.micros, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.ads.raw = jsontest.Edit(t, result,
					jsontest.Replace("/results/0/customer/currencyCode", tc.currency), jsontest.Replace("/results/0/metrics/costMicros", tc.micros))
				// Google told no name, no impressions and no clicks, which are not zero.
				same(t, &v1.ReadAdSpendResponse{
					Rows: []*v1.AdSpendRow{{CampaignId: "7", Day: "2026-11-02", Currency: tc.currency, Spend: tc.want}}, Complete: true,
				}, a.spend("2026-11-02", "2026-11-02", nil))
			})
		})
	}
}

func TestAnAnswerThatCannotBeToldFailsThePage(t *testing.T) {
	edited := func(changes ...jsontest.Change) string { return jsontest.Edit(t, result, changes...) }
	const row = "/results/0"
	for name, raw := range map[string]string{
		"no spend":                edited(jsontest.Remove(row + "/metrics/costMicros")),
		"no currency":             edited(jsontest.Remove(row + "/customer/currencyCode")),
		"a currency of no code":   edited(jsontest.Replace(row+"/customer/currencyCode", "usd")),
		"a negative spend":        edited(jsontest.Replace(row+"/metrics/costMicros", "-1")),
		"a spend with a fraction": edited(jsontest.Replace(row+"/metrics/costMicros", "1.5")),
		"a spend of no number":    edited(jsontest.Replace(row+"/metrics/costMicros", echo)),
		"negative clicks":         edited(jsontest.Add(row+"/metrics/clicks", "-1")),
		"negative impressions":    edited(jsontest.Add(row+"/metrics/impressions", "-1")),
		"a day after the last":    edited(jsontest.Replace(row+"/segments/date", "2026-11-03")),
		"a day before the first":  edited(jsontest.Replace(row+"/segments/date", "2026-11-01")),
		"no campaign":             edited(jsontest.Remove(row + "/campaign/id")),
		"a campaign ID too long":  edited(jsontest.Replace(row+"/campaign/id", "12345678901234567890")),
		"a page to follow":        edited(jsontest.Add("/nextPageToken", "more")),
		// Read as no rows, these would put every day to zero.
		"an answer of nothing": `{}`,
		"a null":               `null`,
		"a page of a proxy":    "<html>" + echo,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.ads.raw = raw
				same(t, &v1.ReadAdSpendResponse{Issue: issueOf(down)}, a.spend("2026-11-02", "2026-11-02", nil))
			})
		})
	}
}

// failure is a refusal as the Google Ads API words it, with a code of one kind.
func failure(kind, code string) string {
	return jsontest.Of(object{"error": object{"message": echo, "details": list{object{
		"@type":  "type.googleapis.com/google.ads.googleads.v26.errors.GoogleAdsFailure",
		"errors": list{object{"errorCode": object{kind: code}, "message": echo}},
	}}}})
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
			api:  adsAPI{status: 403, body: failure("authorizationError", "USER_PERMISSION_DENIED")},
			want: denied, reads: unavailable,
		},
		"a project of test access": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "CLOUD_PROJECT_NOT_APPROVED_FOR_PRODUCTION")},
			want: setup, reads: unavailable,
		},
		"the API not enabled": {
			api:  adsAPI{status: 403, body: `{"error":{"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`},
			want: setup, reads: unavailable,
		},
		"an account that is closed": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "CUSTOMER_NOT_ENABLED")},
			want: setup, reads: unavailable,
		},
		"a user of no account": {
			api:  adsAPI{status: 401, body: failure("authenticationError", "NOT_ADS_USER")},
			want: setup, reads: unavailable,
		},
		"a manager account": {
			api:  adsAPI{status: 400, body: failure("queryError", "REQUESTED_METRICS_FOR_MANAGER")},
			want: setup, setting: "customerId", reads: unavailable,
		},
		"the API disabled for the project": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "PROJECT_DISABLED")},
			want: setup, reads: unavailable,
		},
		"terms not signed": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "MISSING_TOS")},
			want: setup, reads: unavailable,
		},
		"a sign-up not finished": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "INCOMPLETE_SIGNUP")},
			want: setup, reads: unavailable,
		},
		"an organization not approved": {
			api:  adsAPI{status: 401, body: failure("authenticationError", "ORGANIZATION_NOT_APPROVED")},
			want: setup, reads: unavailable,
		},
		"an organization not recognized": {
			api:  adsAPI{status: 401, body: failure("authenticationError", "ORGANIZATION_NOT_RECOGNIZED")},
			want: setup, reads: unavailable,
		},
		"a manager ID of no account": {
			api:  adsAPI{status: 400, body: failure("headerError", "INVALID_LOGIN_CUSTOMER_ID")},
			want: setup, setting: "managerId", reads: unavailable,
		},
		"a manager that does not hold the account": {
			api:  adsAPI{status: 403, body: failure("authorizationError", "INVALID_LOGIN_CUSTOMER_ID_SERVING_CUSTOMER_ID_COMBINATION")},
			want: setup, setting: "managerId", reads: unavailable,
		},
		"a customer ID of no account": {
			api:  adsAPI{status: 401, body: failure("authenticationError", "CUSTOMER_NOT_FOUND")},
			want: setup, setting: "customerId", reads: unavailable,
		},
		"a token that ended": {api: adsAPI{status: 401}, want: invalid, reads: unavailable},
		"another refusal": {
			api:  adsAPI{status: 400, body: failure("queryError", "BAD_FIELD_NAME")},
			want: rejected, reads: unavailable,
		},
		"the quota of a day": {
			api: adsAPI{status: 429, body: jsontest.Edit(t, failure("quotaError", "RESOURCE_EXHAUSTED"),
				jsontest.Add("/error/details/0/errors/0/details", object{"quotaErrorDetails": object{"retryDelay": "3600s"}}))},
			want: throttled, wait: time.Hour, reads: unknown,
		},
		"too fast": {
			api:  adsAPI{status: 429, body: failure("quotaError", "RESOURCE_TEMPORARILY_EXHAUSTED")},
			want: throttled, reads: unknown,
		},
		"a quota of no wait": {
			api: adsAPI{status: 429, body: jsontest.Edit(t, failure("quotaError", "RESOURCE_EXHAUSTED"),
				jsontest.Add("/error/details/0/errors/0/details", object{"quotaErrorDetails": object{"retryDelay": "0s"}}))},
			want: throttled, reads: unknown,
		},
		"a transient error": {api: adsAPI{status: 400, body: failure("internalError", "TRANSIENT_ERROR")}, want: down, reads: unknown},
		"an internal error": {api: adsAPI{status: 400, body: failure("internalError", "INTERNAL_ERROR")}, want: down, reads: unknown},
		"a conflict":        {api: adsAPI{status: 409}, want: down, reads: unknown},
		"a server error":    {api: adsAPI{status: 500}, want: down, reads: unknown},
		"down":              {api: adsAPI{status: 503}, want: down, reads: unknown},
		"past its deadline": {api: adsAPI{status: 504}, want: down, reads: unknown},
		"no answer":         {api: adsAPI{lost: true}, want: down, reads: unknown},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				a.google.ads = tc.api
				issue := &v1.Issue{Kind: tc.want, Setting: tc.setting}
				if tc.wait != 0 {
					issue.RetryAfter = durationpb.New(tc.wait)
				}
				same(t, &v1.ReadAdSpendResponse{Issue: issue}, a.spend("2026-11-02", "2026-11-03", nil))
				// The connection goes on for its audiences.
				same(t, connected(tc.reads), a.check(""))
				a.made(100)
			})
		})
	}
}

func TestTheCheckSaysWhetherSpendIsRead(t *testing.T) {
	each(t, func(t *testing.T, a *audiences) {
		same(t, connected(available), a.check(""))
		assert.Equal(t, []string{probe}, a.google.ads.queries)
	})
}

// Embedded only, as every test of a clock: synctest's does not run while a gRPC connection waits.
func TestASlowGoogleAdsDoesNotFailTheCheck(t *testing.T) {
	// The executor gives a check 5 seconds, and the adapter Google Ads 2 of them at most.
	for name, tc := range map[string]struct{ call, took time.Duration }{
		"from the start": {0, 2 * time.Second},
		"after a token and a list of 3.5 seconds":  {1750 * time.Millisecond, 4500 * time.Millisecond},
		"after a token and a list of nearly all 5": {2400 * time.Millisecond, 4800 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			privateKey()
			synctest.Test(t, func(t *testing.T) {
				a := embedded(t)
				a.google.ads.hang = true
				a.google.before = func(string) { time.Sleep(tc.call) }
				start := time.Now()
				same(t, connected(unknown), a.check(""))
				assert.Equal(t, tc.took, time.Since(start))
			})
		})
	}
}

func TestSpendOfACheckpointThatCannotBeReadAsksNothing(t *testing.T) {
	for name, checkpoint := range map[string]string{
		"no day": "x", "a day with a quote": "2026-11-02'", "a day before the first": "2026-11-01", "a day after the last": "2026-11-04", "a campaign of no number": "2026-11-02 x",
		"a query": "2026-11-02 1 OR 1", "no campaign after the space": "2026-11-02 ",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *audiences) {
				same(t, &v1.ReadAdSpendResponse{Issue: issueOf(rejected)}, a.spend("2026-11-02", "2026-11-03", []byte(checkpoint)))
				assert.Empty(t, a.google.calls)
				assert.Empty(t, a.google.ads.queries)
			})
		})
	}
}
