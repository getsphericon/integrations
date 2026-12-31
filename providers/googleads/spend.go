package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	// adsURL is the Google Ads API. Its versions are sunset about a year after their release, this one in
	// November 2027 (https://developers.google.com/google-ads/api/docs/sunset-dates).
	adsURL   = "https://googleads.googleapis.com/v26/customers/"
	adsScope = "https://www.googleapis.com/auth/adwords"

	// spendPermission is the lowest access level of Google Ads that reads reports.
	spendPermission = "Read only"
	// historyDays is three years. Google keeps figures by day for 37 months.
	historyDays = 1095
	// spendPage is how many rows one page asks for. With names of the longest kind they stay within the 2 MiB
	// of a response, and within one page of Google's, which holds 10,000.
	spendPage = 1000
	// probeTimeout is the longest a check of a connection waits for Google Ads, and probeMargin what the probe
	// leaves of the check's deadline, so that what is known by then is still answered.
	probeTimeout = 2 * time.Second
	probeMargin  = 500 * time.Millisecond
)

var (
	// adsSetupReasons say that something is to be done at Google Cloud or Google Ads first: the API is to be
	// enabled, terms are to be signed, the project or its organization is to get access to real accounts, or the
	// account is not one that serves.
	adsSetupReasons = []string{
		"SERVICE_DISABLED", "PROJECT_DISABLED", "CLOUD_PROJECT_NOT_APPROVED_FOR_PRODUCTION",
		"ORGANIZATION_NOT_APPROVED", "ORGANIZATION_NOT_RECOGNIZED", "MISSING_TOS", "INCOMPLETE_SIGNUP",
		"CUSTOMER_NOT_ENABLED", "NOT_ADS_USER",
	}

	campaignID = regexp.MustCompile("^[0-9]{1,19}$")
	integer    = regexp.MustCompile("^[0-9]+$")
	currency   = regexp.MustCompile("^[A-Z]{3}$")
)

// explainAds reads what the Google Ads API says beside the status.
func explainAds(answer exchange.Answer) *v1.Issue {
	if answer.Status >= 200 && answer.Status < 300 {
		return nil
	}
	reasons := reasonsOf(answer.Body)
	var refused struct {
		Error struct {
			Details []struct {
				Errors []struct {
					Code    map[string]string `json:"errorCode"`
					Details struct {
						Quota struct {
							RetryDelay string `json:"retryDelay"`
						} `json:"quotaErrorDetails"`
					} `json:"details"`
				} `json:"errors"`
			} `json:"details"`
		} `json:"error"`
	}
	var wait *durationpb.Duration
	if json.Unmarshal(answer.Body, &refused) == nil {
		for _, detail := range refused.Error.Details {
			for _, failure := range detail.Errors {
				for _, code := range failure.Code {
					reasons = append(reasons, code)
				}
				if delay, err := time.ParseDuration(failure.Details.Quota.RetryDelay); err == nil && delay > 0 {
					wait = durationpb.New(delay)
				}
			}
		}
	}
	switch {
	// A manager account has no figures of its own: the setting has to name an account that serves ads.
	case named(reasons, "REQUESTED_METRICS_FOR_MANAGER", "CUSTOMER_NOT_FOUND"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: customerSetting}
	case named(reasons, "INVALID_LOGIN_CUSTOMER_ID", "INVALID_LOGIN_CUSTOMER_ID_SERVING_CUSTOMER_ID_COMBINATION"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: managerSetting}
	case named(reasons, adsSetupReasons...):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case answer.Status == http.StatusConflict, named(reasons, "TRANSIENT_ERROR", "INTERNAL_ERROR"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	case answer.Status == http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED, RetryAfter: wait}
	}
	return nil
}

// adsRow is one campaign on one day. The API writes its 64-bit numbers as strings, and leaves out what it
// does not tell.
type adsRow struct {
	Campaign struct {
		ID   json.Number `json:"id"`
		Name string      `json:"name"`
	} `json:"campaign"`
	Customer struct {
		Currency string `json:"currencyCode"`
	} `json:"customer"`
	Segments struct {
		Day string `json:"date"`
	} `json:"segments"`
	Metrics struct {
		Cost        *json.Number `json:"costMicros"`
		Impressions *json.Number `json:"impressions"`
		Clicks      *json.Number `json:"clicks"`
	} `json:"metrics"`
}

// report is the rows of one query. The query has a LIMIT below the size of a page of Google's, so no token
// of a next page is followed.
func (s *session) report(ctx context.Context, query string) ([]adsRow, error) {
	request := s.ads.Request(ctx).SetAuthToken(s.token).SetBody(map[string]string{"query": query})
	if s.manager != "" {
		request.SetHeader("login-customer-id", s.manager)
	}
	var page struct {
		// Every answer names the fields it was asked for, one of no rows too: an answer without them is not
		// read as an account that spent nothing.
		Fields string   `json:"fieldMask" exchange:"required"`
		Rows   []adsRow `json:"results"`
		Next   string   `json:"nextPageToken"`
	}
	answer, err := s.ads.Do(request, http.MethodPost, adsURL+s.customer+"/googleAds:search", &page)
	switch {
	case err != nil:
		return nil, err
	case answer.Issue != nil:
		return nil, &refusal{answer.Issue}
	case page.Next != "":
		return nil, errResponse
	}
	return page.Rows, nil
}

// spendRow is the row of the contract. A spend or a currency that Google left out is not guessed.
func spendRow(row adsRow, first, last string) (*v1.AdSpendRow, bool) {
	day := row.Segments.Day
	if !campaignID.MatchString(row.Campaign.ID.String()) || day < first || day > last || !currency.MatchString(row.Customer.Currency) {
		return nil, false
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil || row.Metrics.Cost == nil {
		return nil, false
	}
	micros := row.Metrics.Cost.String()
	if !integer.MatchString(micros) {
		return nil, false
	}
	// A million micros are one unit of every currency, one of no or three decimals too.
	spend, err := decimal.NewFromString(micros)
	if err != nil {
		return nil, false
	}
	read := &v1.AdSpendRow{
		CampaignId: row.Campaign.ID.String(), CampaignName: row.Campaign.Name, Day: day, Currency: row.Customer.Currency,
		Spend: spend.Shift(-6).String(),
	}
	for _, count := range []struct {
		from *json.Number
		to   **int64
	}{{row.Metrics.Impressions, &read.Impressions}, {row.Metrics.Clicks, &read.Clicks}} {
		if count.from == nil {
			continue
		}
		value, err := strconv.ParseInt(count.from.String(), 10, 64)
		if err != nil || value < 0 {
			return nil, false
		}
		*count.to = &value
	}
	return read, true
}

// position is where a read goes on: at the start of a day, or after a campaign of a day whose campaigns do not
// fit in one page.
type position struct{ day, after string }

func positionOf(checkpoint []byte, first, last string) (position, bool) {
	if len(checkpoint) == 0 {
		return position{day: first}, true
	}
	day, after, found := strings.Cut(string(checkpoint), " ")
	_, err := time.Parse(time.DateOnly, day)
	return position{day, after}, err == nil && day >= first && day <= last && (!found || campaignID.MatchString(after))
}

func (p position) encode() []byte { return []byte(strings.TrimSuffix(p.day+" "+p.after, " ")) }

// spendPageAt reads the page at a position. It names the last row it has read and never counts rows: Google
// may drop or add one between two pages, and a count would then skip or repeat another. A query has no "after
// this day and campaign", so a page ends before the day it could not read whole, and a day longer than a page
// is read by itself, campaign by campaign.
func (s *session) spendPageAt(ctx context.Context, at position, last string) (*v1.ReadAdSpendResponse, error) {
	days := fmt.Sprintf("segments.date BETWEEN '%s' AND '%s' ORDER BY segments.date, campaign.id", at.day, last)
	until := last
	if at.after != "" {
		days = fmt.Sprintf("segments.date = '%s' AND campaign.id > %s ORDER BY campaign.id", at.day, at.after)
		until = at.day
	}
	// Removed and paused campaigns spent money too, and every type of campaign is one: nothing is filtered.
	rows, err := s.report(ctx, fmt.Sprintf("SELECT campaign.id, campaign.name, customer.currency_code, segments.date, "+
		"metrics.cost_micros, metrics.impressions, metrics.clicks FROM campaign WHERE %s LIMIT %d", days, spendPage))
	if err != nil {
		return nil, err
	}
	response := &v1.ReadAdSpendResponse{}
	for _, row := range rows {
		read, ok := spendRow(row, at.day, until)
		if !ok {
			return nil, errResponse
		}
		response.Rows = append(response.Rows, read)
	}
	full := len(response.Rows) >= spendPage
	switch {
	case full:
		end := response.Rows[len(response.Rows)-1]
		next := position{day: end.GetDay()}
		if cut := slices.IndexFunc(response.Rows, func(row *v1.AdSpendRow) bool { return row.GetDay() == next.day }); at.after == "" && cut > 0 {
			response.Rows = response.Rows[:cut]
		} else {
			next.after = end.GetCampaignId()
		}
		response.Checkpoint = next.encode()
	case at.after != "" && at.day < last:
		// The day was parsed with the checkpoint.
		day, _ := time.Parse(time.DateOnly, at.day)
		response.Checkpoint = position{day: day.AddDate(0, 0, 1).Format(time.DateOnly)}.encode()
	default:
		response.Complete = true
	}
	return response, nil
}

// ReadAdSpend reads what the campaigns of the account spent. A manager account is not expanded into its
// accounts: each of them is connected by itself, so no spend is counted twice.
func (a *Adapter) ReadAdSpend(ctx context.Context, req *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	held, ok := accountOf(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if !ok {
		return &v1.ReadAdSpendResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	at, ok := positionOf(req.GetCheckpoint(), req.GetFirstDay(), req.GetLastDay())
	if !ok {
		return &v1.ReadAdSpendResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}}, nil
	}
	var response *v1.ReadAdSpendResponse
	open, err := a.open(ctx, held, adsScope)
	if err == nil {
		response, err = open.spendPageAt(ctx, at, req.GetLastDay())
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, errResponse) {
		err = unavailable
	}
	issue, err := issueIn(err)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ReadAdSpendResponse{Issue: issue}, nil
	}
	return response, nil
}

// readsSpend says whether the account tells its spend, which costs one query. A failure that passes leaves
// it unknown.
func (s *session) readsSpend(ctx context.Context) v1.CheckState {
	end := time.Now().Add(probeTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-probeMargin).Before(end) {
		end = deadline.Add(-probeMargin)
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	_, err := s.report(ctx, "SELECT metrics.cost_micros FROM campaign WHERE segments.date DURING TODAY LIMIT 1")
	refused, ok := errors.AsType[*refusal](err)
	switch {
	case err == nil:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case !ok, errors.Is(refused, unavailable), refused.issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	}
	return v1.CheckState_CHECK_STATE_UNAVAILABLE
}
