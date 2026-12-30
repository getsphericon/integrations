package salesforce_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/salesforce"
	"google.golang.org/protobuf/proto"
)

const (
	opportunityPath  = "/services/data/v66.0/sobjects/Opportunity/describe"
	organizationPath = "/services/data/v66.0/connect/organization"
)

// revision is a record of the stage history: the stage an opportunity had from a moment on.
type revision struct {
	at            time.Time
	stage, amount string
}

type opportunity struct {
	history []revision
	// currency is the opportunity's own, in an organization with several.
	currency string
	// email is that of the primary contact, "" of one without; noRole and hidden leave nobody to name.
	email          string
	noRole, hidden bool
	// now is what the opportunity holds where its history does not tell it, and created when it was added where
	// no record of the history says it.
	now     *revision
	created time.Time
	// first is the stage it was added in, where no record of the history says it.
	first string
	// restaged is its LastStageChangeDate, where that is not the time of a record.
	restaged time.Time
}

func (o opportunity) present() revision {
	if o.now != nil {
		return *o.now
	}
	return o.history[len(o.history)-1]
}

func (o opportunity) added() time.Time {
	switch {
	case !o.created.IsZero():
		return o.created
	case len(o.history) != 0:
		return o.history[0].at
	default:
		return o.present().at
	}
}

// stageChanged is when the stage last changed, "" when it never did.
func (o opportunity) stageChanged() string {
	if !o.restaged.IsZero() {
		return stamp(o.restaged)
	}
	name, changed := o.first, ""
	if name == "" && len(o.history) != 0 {
		name = o.history[0].stage
	}
	for _, row := range o.history {
		if row.stage != name {
			changed = stamp(row.at)
		}
		name = row.stage
	}
	return changed
}

var (
	wonStages    = map[string]bool{"Closed Won": true, "Booked": true}
	closedStages = map[string]bool{"Closed Won": true, "Booked": true, "Closed Lost": true, "Dropped": true}
)

func at(day int) time.Time { return time.Date(2026, time.December, day, 10, 0, 0, 0, time.UTC) }

func stamp(t time.Time) string { return t.Format("2006-01-02T15:04:05.000-0700") }

func contactID(n int) string { return "003" + fmt.Sprintf("%015d", n) }

// crm is an organization with the opportunities. single is its currency when it has only one.
func crm(t *testing.T, single string, all ...opportunity) organization {
	t.Helper()
	currencyField := `,{"name":"CurrencyIsoCode","type":"picklist"}`
	if single != "" {
		currencyField = ""
	}
	// Records come in batches of 200, so a long history takes the adapter from one batch to the next.
	var rest []string
	batch := func(records []string) (int, string) {
		next := ""
		if len(records) > 200 {
			records, rest = records[:200], records[200:]
			next = `,"nextRecordsUrl":"/services/data/v66.0/query/more-200"`
		}
		return 200, `{"records":[` + strings.Join(records, ",") + `]` + next + `}`
	}
	named := func(query string, n int) bool { return strings.Contains(query, "'"+id(n)+"'") }
	return organization{
		opportunityPath:                       says(200, `{"fields":[{"name":"Id","type":"id"},{"name":"Amount","type":"currency"},{"name":"StageName","type":"picklist"}`+currencyField+`]}`),
		organizationPath:                      says(200, `{"name":"Example","features":{"multiCurrency":false,"defaultCurrencyIsoCode":"`+single+`"}}`),
		"/services/data/v66.0/query/more-200": func(*http.Request, string) (int, string) { return batch(rest) },
		queryPath: func(req *http.Request, _ string) (int, string) {
			query := req.URL.Query().Get("q")
			var records []string
			switch {
			case strings.HasSuffix(query, "LIMIT 1"):
				// What a check of a Connection reads.
			case strings.Contains(query, "FROM OpportunityStage"):
				for _, name := range []string{"Prospecting", "Qualification", "Closed Won", "Booked", "Closed Lost", "Dropped"} {
					records = append(records, fmt.Sprintf(`{"ApiName":%q,"IsWon":%t,"IsClosed":%t}`, name, wonStages[name], closedStages[name]))
				}
			case strings.Contains(query, "FROM OpportunityHistory"):
				for n, opportunity := range all {
					if !named(query, n) {
						continue
					}
					// The order of the answer is not relied on.
					for r := len(opportunity.history) - 1; r >= 0; r-- {
						row := opportunity.history[r]
						amount := row.amount
						if amount == "" {
							amount = "null"
						}
						records = append(records, fmt.Sprintf(`{"Id":"008%09d%06d","OpportunityId":%q,"StageName":%q,"Amount":%s,"CreatedDate":%q}`,
							n, r, id(n), row.stage, amount, stamp(row.at)))
					}
				}
			case strings.Contains(query, "FROM OpportunityContactRole"):
				if !strings.Contains(query, "IsPrimary = true") {
					t.Errorf("query = %s", query)
				}
				for n, opportunity := range all {
					if named(query, n) && !opportunity.noRole {
						records = append(records, fmt.Sprintf(`{"OpportunityId":%q,"ContactId":%q}`, id(n), contactID(n)))
					}
				}
			case strings.Contains(query, "FROM Contact"):
				for n, opportunity := range all {
					if strings.Contains(query, "'"+contactID(n)+"'") && !opportunity.hidden {
						records = append(records, fmt.Sprintf(`{"Id":%q,"Email":%q,"FirstName":"Ada","LastName":null}`, contactID(n), opportunity.email))
					}
				}
			case strings.Contains(query, "FROM Opportunity "):
				bound := map[string]time.Time{}
				for _, match := range moment.FindAllStringSubmatch(query, -1) {
					bound[match[1]], _ = time.Parse(time.RFC3339, match[2])
				}
				for n, opportunity := range all {
					if (len(opportunity.history) == 0 && opportunity.now == nil) || strings.Contains(query, "Id > '"+id(n)) {
						continue
					}
					now := opportunity.present()
					if now.at.Before(bound[">="]) {
						continue
					}
					amount := now.amount
					if amount == "" {
						amount = "null"
					}
					records = append(records, fmt.Sprintf(`{"Id":%q,"SystemModstamp":%q,"CreatedDate":%q,"LastStageChangeDate":%q,"Amount":%s,"StageName":%q,"IsWon":%t,"IsClosed":%t,"CurrencyIsoCode":%q}`,
						id(n), stamp(now.at), stamp(opportunity.added()), opportunity.stageChanged(), amount, now.stage, wonStages[now.stage], closedStages[now.stage], opportunity.currency))
				}
			default:
				t.Errorf("query = %s", query)
			}
			return batch(records)
		},
	}
}

func ofOpportunities(req *v1.ReadImportPageRequest) {
	req.StreamId, req.SyncMode = "opportunities", "backfill"
}

// events are the Events of a read of every page, without the Identify ones.
func events(t *testing.T, executor integrations.Executor) []*v1.EventSourceResult {
	t.Helper()
	var out []*v1.EventSourceResult
	var checkpoint []byte
	for range 20 {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) {
			ofOpportunities(req)
			req.Checkpoint = checkpoint
		})
		if page.GetIssue() != nil {
			t.Fatalf("issue = %v", page.GetIssue())
		}
		for _, operation := range page.GetOperations() {
			if event := operation.GetEvent(); event.GetIdentify() == nil {
				out = append(out, event)
			}
		}
		if page.GetComplete() {
			return out
		}
		checkpoint = page.GetCheckpoint()
	}
	t.Fatal("the read does not end")
	return nil
}

func TestWonDeals(t *testing.T) {
	for name, limits := range map[string]integrationstest.DealCRM{"several currencies": {}, "one currency": {OneCurrency: true}} {
		t.Run(name, func(t *testing.T) {
			integrationstest.WonDeals(t, limits, func(t *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
				deal := opportunity{currency: history.Currency, email: "ada@example.com", noRole: history.Nobody}
				deal.history = []revision{{at: time.Date(2026, time.November, 30, 10, 0, 0, 0, time.UTC), stage: "Prospecting", amount: history.Amount}}
				for _, move := range slices.Concat(history.Moves, history.Later) {
					stage := "Qualification"
					switch {
					case move.Won && move.Elsewhere:
						stage = "Booked"
					case move.Won:
						stage = "Closed Won"
					}
					deal.history = append(deal.history, revision{move.At, stage, history.Amount})
				}
				if history.Edited {
					last := deal.history[len(deal.history)-1]
					deal.history = append(deal.history, revision{last.at.Add(time.Hour), last.stage, history.Amount})
				}
				single := ""
				if limits.OneCurrency {
					single = history.Currency
				}
				return integrationstest.DealReport{
					// Two operations are those of one change, so each page holds one.
					Provider: salesforce.WithPageOperations(salesforce.New(&http.Client{Transport: withToken(crm(t, single, deal))}), 2),
					Read: &v1.ReadImportPageRequest{
						Account:  &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Id: organizationID, Access: integrations.ByCredentials(app)},
						StreamId: "opportunities", SyncMode: "backfill",
					},
				}
			})
		})
	}
}

func withToken(org organization) organization {
	org[tokenPath] = says(200, tokenAnswer)
	return org
}

// The history of one opportunity, through every kind of change.
func TestTheChangesOfAnOpportunityAreTold(t *testing.T) {
	deal := opportunity{currency: "USD", email: "ada@example.com", history: []revision{
		{at(1), "Prospecting", "100"},
		{at(2), "Qualification", "100"},
		{at(3), "Closed Won", "1.5E7"},
		{at(4), "Closed Won", "1.5E7"},
		{at(5), "Booked", "200"},
		{at(6), "Qualification", "200"},
		{at(7), "Closed Lost", "200"},
		{at(8), "Dropped", "200"},
		{at(9), "Closed Won", "0.10"},
		{at(10), "Closed Lost", "0.10"},
		// Two changes within one second, after which the opportunity is what it was.
		{at(11), "Closed Won", "5"},
		{at(11), "Closed Lost", "5"},
	}}
	each(t, crm(t, "", deal), func(t *testing.T, executor integrations.Executor) {
		told := events(t, executor)
		var got []string
		for _, event := range told {
			track := event.GetTrack()
			line := fmt.Sprintf("%d %s", event.GetOccurredAt().AsTime().Day(), track.GetAction())
			if won := track.GetDealWon(); won != nil {
				line += " won " + won.GetAmount() + " " + won.GetCurrency()
			}
			if track.GetDealLeftWon() != nil {
				line += " left"
			}
			if event.GetEmail() != "ada@example.com" {
				t.Errorf("email of %v", event)
			}
			got = append(got, line)
		}
		want := []string{
			"1 Deal Created", "2 Deal Stage Changed", "3 Deal Won won 15000000 USD", "5 Deal Stage Changed",
			"6 Deal Stage Changed left", "7 Deal Lost", "8 Deal Stage Changed", "9 Deal Won won 0.1 USD", "10 Deal Lost left",
		}
		if !slices.Equal(got, want) {
			t.Errorf("told %q\nwant %q", got, want)
		}
		var properties map[string]any
		if err := json.Unmarshal(told[2].GetTrack().GetPropertiesJson(), &properties); err != nil || properties["stage"] != "Closed Won" {
			t.Errorf("properties = %v, %v", properties, err)
		}
		if !slices.EqualFunc(told, events(t, executor), func(a, b *v1.EventSourceResult) bool { return proto.Equal(a, b) }) {
			t.Error("a second read tells something else")
		}
	})
}

// An amount is written as Salesforce holds it, whatever a float would make of it.
func TestAnAmountStaysExact(t *testing.T) {
	for written, want := range map[string]string{"12345678901234567.89": "12345678901234567.89", "1.234567890123456789E7": "12345678.90123456789", "0.0": "", "null": ""} {
		deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Closed Won", written}}}
		each(t, crm(t, "USD", deal), func(t *testing.T, executor integrations.Executor) {
			won := events(t, executor)[0].GetTrack().GetDealWon()
			if won.GetAmount() != want || won.GetCurrency() != "USD" {
				t.Errorf("%s: won = %v", written, won)
			}
		})
	}
}

func TestAnOpportunityAboutNobodyIsIgnoredWithItsReason(t *testing.T) {
	won := []revision{{at(1), "Closed Won", "5"}, {at(2), "Closed Lost", "5"}}
	for reason, deal := range map[string]opportunity{
		"the opportunity has no primary contact role":            {history: won, noRole: true},
		"the opportunity's primary contact cannot be read":       {history: won, hidden: true},
		"the opportunity's primary contact has no email address": {history: won},
	} {
		each(t, crm(t, "USD", deal), func(t *testing.T, executor integrations.Executor) {
			told := events(t, executor)
			if len(told) != 2 || told[0].GetIgnore().GetReason() != reason {
				t.Fatalf("%s: told %v", reason, told)
			}
			// That it left Won is told all the same, about nobody.
			if left := told[1]; left.GetTrack().GetDealLeftWon().GetExternalId() != id(0) || left.GetEmail() != "" {
				t.Errorf("%s: left = %v", reason, left)
			}
		})
	}
}

// More changes than one page holds, in one opportunity and across several, are each told once.
func TestALongHistoryIsSplitBetweenPages(t *testing.T) {
	long := opportunity{email: "ada@example.com"}
	for n := range 601 {
		stage := "Qualification"
		if n%2 == 1 {
			stage = "Closed Won"
		}
		long.history = append(long.history, revision{at(1).Add(time.Duration(n) * time.Minute), stage, "1"})
	}
	short := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "1"}}}
	for name, all := range map[string][]opportunity{"first": {long, short}, "second": {short, long}} {
		each(t, crm(t, "USD", all...), func(t *testing.T, executor integrations.Executor) {
			seen := map[string]bool{}
			told := events(t, executor)
			for _, event := range told {
				seen[event.GetMessageId()] = true
			}
			if len(told) != 602 || len(seen) != 602 {
				t.Errorf("%s: told %d, %d of them different, of 602", name, len(told), len(seen))
			}
		})
	}
}

// 120 opportunities changed at one moment, and those already read change again between the pages.
func TestChangedOpportunitiesAreReadWithoutGaps(t *testing.T) {
	from := at(1)
	until := from.Add(time.Hour)
	moments := slices.Repeat([]time.Time{from.Add(time.Minute)}, 120)
	changed := people(t, moments)
	all := make([]opportunity, len(moments))
	for n := range all {
		all[n] = opportunity{email: "ada@example.com", history: []revision{{from, "Prospecting", "1"}}}
	}
	org := crm(t, "USD", all...)
	rest := org[queryPath]
	org[queryPath] = func(req *http.Request, body string) (int, string) {
		if strings.Contains(req.URL.Query().Get("q"), "FROM Opportunity ") {
			status, answer := changed[queryPath](req, body)
			return status, strings.ReplaceAll(answer, `"SystemModstamp":`, `"CreatedDate":"`+stamp(from)+`","SystemModstamp":`)
		}
		return rest(req, body)
	}
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		original := slices.Clone(moments)
		defer copy(moments, original)
		seen := map[string]bool{}
		var checkpoint []byte
		for number := range 10 {
			page := read(t, executor, func(req *v1.ReadImportPageRequest) {
				ofOpportunities(req)
				req.Checkpoint = checkpoint
				req.Window = &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339), UpdatedUntil: until.Format(time.RFC3339)}
			})
			for _, operation := range page.GetOperations() {
				seen[operation.GetEvent().GetMessageId()] = true
			}
			if page.GetComplete() {
				break
			}
			checkpoint, moments[number] = page.GetCheckpoint(), until
		}
		if len(seen) != 120 {
			t.Errorf("read %d of 120", len(seen))
		}
	})
}

func TestWhatStopsAReadOfOpportunities(t *testing.T) {
	refusal := func(status int, code string) func(*http.Request, string) (int, string) {
		return says(status, `[{"errorCode":"`+code+`"}]`)
	}
	for name, test := range map[string]struct {
		describe, query func(*http.Request, string) (int, string)
		want            v1.IssueKind
	}{
		"no access to opportunities": {describe: refusal(404, "NOT_FOUND"), want: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"a hidden amount":            {describe: says(200, `{"fields":[{"name":"StageName","type":"picklist"}]}`), want: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a hidden field":             {query: refusal(400, "INVALID_FIELD"), want: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a hidden object":            {query: refusal(400, "INVALID_TYPE"), want: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"the daily limit":            {query: refusal(403, "REQUEST_LIMIT_EXCEEDED"), want: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"too many requests":          {query: says(429, ``), want: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a slow query":               {query: refusal(400, "QUERY_TIMEOUT"), want: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"an outage":                  {query: says(503, ``), want: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		org := crm(t, "", opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"})
		if test.describe != nil {
			org[opportunityPath] = test.describe
		}
		if test.query != nil {
			// The history is refused after the opportunities were read.
			rest := org[queryPath]
			org[queryPath] = func(req *http.Request, body string) (int, string) {
				if strings.Contains(req.URL.Query().Get("q"), "FROM OpportunityHistory") {
					return test.query(req, body)
				}
				return rest(req, body)
			}
		}
		each(t, org, func(t *testing.T, executor integrations.Executor) {
			page := read(t, executor, ofOpportunities)
			if page.GetIssue().GetKind() != test.want || len(page.GetOperations()) != 0 || page.GetComplete() {
				t.Errorf("%s: page = %v", name, page)
			}
		})
	}
}

// lines are what the Events say, one line each.
func lines(told []*v1.EventSourceResult) []string {
	var out []string
	for _, event := range told {
		track := event.GetTrack()
		line := fmt.Sprintf("%d %s", event.GetOccurredAt().AsTime().Day(), track.GetAction())
		if won := track.GetDealWon(); won != nil {
			line += " won " + won.GetAmount()
		}
		if track.GetDealLeftWon() != nil {
			line += " left"
		}
		out = append(out, line)
	}
	return out
}

// told is what a read of the opportunity says, with the message ids.
func told(t *testing.T, deal opportunity) (said, messages []string) {
	t.Helper()
	each(t, crm(t, "USD", deal), func(t *testing.T, executor integrations.Executor) {
		events := events(t, executor)
		said, messages = lines(events), nil
		for _, event := range events {
			messages = append(messages, event.GetMessageId())
		}
	})
	return said, messages
}

// After a stage the organization no longer has, nothing says whether the deal was won: a winning stage makes no
// winning, and another says it has left Won.
func TestAStageNoLongerKnownSaysNothingOfTheDeal(t *testing.T) {
	for name, test := range map[string]struct {
		history []revision
		want    []string
	}{
		"then open": {
			[]revision{{at(1), "Prospecting", "1"}, {at(2), "Removed", "1"}, {at(3), "Qualification", "1"}},
			[]string{"1 Deal Created", "2 Deal Stage Changed", "3 Deal Stage Changed left"},
		},
		"then won": {
			[]revision{{at(1), "Prospecting", "1"}, {at(2), "Removed", "1"}, {at(3), "Closed Won", "1"}, {at(4), "Closed Lost", "1"}},
			[]string{"1 Deal Created", "2 Deal Stage Changed", "3 Deal Stage Changed", "4 Deal Lost left"},
		},
		"won before it": {
			[]revision{{at(1), "Closed Won", "1"}, {at(2), "Removed", "1"}, {at(3), "Booked", "1"}},
			[]string{"1 Deal Created won 1", "2 Deal Stage Changed", "3 Deal Stage Changed"},
		},
	} {
		if got, _ := told(t, opportunity{email: "ada@example.com", history: test.history}); !slices.Equal(got, test.want) {
			t.Errorf("%s: told %q, want %q", name, got, test.want)
		}
	}
}

// An opportunity that never changed has no history, and may gain one with or without a record of its adding.
func TestAnOpportunityWithoutHistoryIsToldFromItself(t *testing.T) {
	deal := func(history []revision, now revision) opportunity {
		out := opportunity{email: "ada@example.com", created: at(1), history: history, first: now.stage}
		if len(history) == 0 {
			out.now = &now
		}
		return out
	}
	won, open := revision{at(1), "Closed Won", "5"}, revision{at(1), "Prospecting", "5"}
	for name, test := range map[string]struct {
		before revision
		after  []revision
		want   []string
	}{
		"added as won, its amount changed":  {won, []revision{{at(3), "Closed Won", "7"}}, []string{"1 Deal Created won 7"}},
		"and the adding recorded":           {won, []revision{won, {at(3), "Closed Won", "7"}}, []string{"1 Deal Created won 5"}},
		"added as won, then lost":           {won, []revision{{at(3), "Closed Won", "7"}, {at(4), "Closed Lost", "7"}}, []string{"1 Deal Created", "3 Deal Stage Changed", "4 Deal Lost left"}},
		"added open, then won":              {open, []revision{{at(3), "Closed Won", "5"}}, []string{"1 Deal Created", "3 Deal Won won 5"}},
		"added open, won after other stage": {open, []revision{{at(2), "Qualification", "5"}, {at(3), "Closed Won", "5"}}, []string{"1 Deal Created", "2 Deal Stage Changed left", "3 Deal Won won 5"}},
	} {
		first, ids := told(t, deal(nil, test.before))
		wantFirst := "1 Deal Created"
		if test.before == won {
			wantFirst = "1 Deal Created won 5"
		}
		if !slices.Equal(first, []string{wantFirst}) {
			t.Errorf("%s: at first told %q", name, first)
		}
		got, later := told(t, deal(test.after, test.before))
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: told %q, want %q", name, got, test.want)
		}
		if len(later) == 0 || later[0] != ids[0] {
			t.Errorf("%s: the adding is %q, and was %q", name, later, ids)
		}
	}
}

// Salesforce does not say that LastStageChangeDate is the time of the record of that change.
func TestAWinningWithoutARecordOfTheAddingNeedsNoExactStageTime(t *testing.T) {
	for _, apart := range []time.Duration{-time.Second, time.Second} {
		got, _ := told(t, opportunity{
			email: "ada@example.com", created: at(1), first: "Prospecting",
			history: []revision{{at(3), "Closed Won", "5"}}, restaged: at(3).Add(apart),
		})
		if want := []string{"1 Deal Created", "3 Deal Won won 5"}; !slices.Equal(got, want) {
			t.Errorf("%s apart: told %q, want %q", apart, got, want)
		}
	}
}

// What the README says the history cannot tell: added as won without a history, a move to another won stage is a
// winning anew.
func TestAMoveBetweenWonStagesAfterAnUnrecordedAddingIsWonAnew(t *testing.T) {
	deal := opportunity{email: "ada@example.com", created: at(1), now: &revision{at(1), "Closed Won", "5"}}
	before, _ := told(t, deal)
	deal.first, deal.now, deal.history = "Closed Won", nil, []revision{{at(3), "Booked", "5"}}
	after, _ := told(t, deal)
	if !slices.Equal(before, []string{"1 Deal Created won 5"}) || !slices.Equal(after, []string{"1 Deal Created", "3 Deal Won won 5"}) {
		t.Errorf("told %q, and later %q", before, after)
	}
}

// The order of two records of one second is not told, so the choice between them does not follow the stage the
// opportunity holds by the time of a read.
func TestRecordsOfOneSecondAreReadAlikeEveryTime(t *testing.T) {
	history := []revision{{at(1), "Prospecting", "1"}, {at(2), "Closed Won", "1"}, {at(2), "Qualification", "1"}}
	first, ids := told(t, opportunity{email: "ada@example.com", history: history, now: &revision{at(2), "Closed Won", "1"}})
	later, again := told(t, opportunity{email: "ada@example.com", history: append(slices.Clone(history), revision{at(3), "Closed Lost", "1"})})
	if len(later) < len(first) || !slices.Equal(first, later[:len(first)]) || !slices.Equal(ids, again[:len(ids)]) {
		t.Errorf("told %q (%q), and later %q (%q)", first, ids, later, again)
	}
}

// A backfill takes what happened before its bound.
func TestABackfillStopsAtItsBound(t *testing.T) {
	deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "1"}, {at(2), "Closed Won", "1"}, {at(3), "Closed Lost", "1"}}}
	each(t, crm(t, "USD", deal), func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) {
			ofOpportunities(req)
			req.Window = &v1.ImportReadWindow{OccurredBefore: at(3).Format(time.RFC3339)}
		})
		var got []*v1.EventSourceResult
		for _, operation := range page.GetOperations() {
			if event := operation.GetEvent(); event.GetTrack() != nil {
				got = append(got, event)
			}
		}
		if want := []string{"1 Deal Created", "2 Deal Won won 1"}; !page.GetComplete() || !slices.Equal(lines(got), want) {
			t.Errorf("told %q, want %q", lines(got), want)
		}
	})
}

// A transaction may commit long after it stamped its change.
func TestOpportunitiesAreReadFromAQuarterOfAnHourBefore(t *testing.T) {
	from := at(2)
	for before, want := range map[time.Duration]int{14 * time.Minute: 1, 16 * time.Minute: 0} {
		deal := opportunity{email: "ada@example.com", history: []revision{{from.Add(-before), "Prospecting", "1"}}}
		each(t, crm(t, "USD", deal), func(t *testing.T, executor integrations.Executor) {
			page := read(t, executor, func(req *v1.ReadImportPageRequest) {
				ofOpportunities(req)
				req.Window = &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339), UpdatedUntil: from.Add(time.Hour).Format(time.RFC3339)}
			})
			if got := len(page.GetOperations()) / 2; got != want {
				t.Errorf("%s before: read %d", before, got)
			}
		})
	}
}

// The check asks for the currency as a read does, so that a refusal of it shows there.
func TestARefusedCurrencyIsNamedByTheReadAndTheCheck(t *testing.T) {
	org := crm(t, "USD", opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"})
	org[organizationPath] = says(403, `[{"errorCode":"FUNCTIONALITY_NOT_ENABLED"}]`)
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, ofOpportunities)
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Access: integrations.ByCredentials(app)},
		})
		denied := v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
		if err != nil || page.GetIssue().GetKind() != denied || report.GetImportStreams()[2].GetIssue().GetKind() != denied ||
			report.GetPermissions()[0].GetAvailability() != v1.CheckState_CHECK_STATE_UNAVAILABLE {
			t.Errorf("page = %v, check = %v, %v", page, report, err)
		}
	})
}

// A Connection whose user may not read the history keeps its people.
func TestTheCheckSaysWhetherWonDealsCanBeTold(t *testing.T) {
	for code, want := range map[string]v1.CheckState{"": v1.CheckState_CHECK_STATE_AVAILABLE, "INVALID_TYPE": v1.CheckState_CHECK_STATE_UNAVAILABLE} {
		org := organization{opportunityPath: says(200, `{"fields":[{"name":"Amount"},{"name":"StageName"},{"name":"CurrencyIsoCode"}]}`), queryPath: func(req *http.Request, _ string) (int, string) {
			if code != "" && strings.Contains(req.URL.Query().Get("q"), "FROM OpportunityHistory") {
				return 400, `[{"errorCode":"` + code + `"}]`
			}
			return 200, `{"records":[]}`
		}}
		each(t, org, func(t *testing.T, executor integrations.Executor) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Access: integrations.ByCredentials(app)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetPermissions()) != 1 {
				t.Fatalf("check returned %v, %v", report, err)
			}
			permission := report.GetPermissions()[0]
			if permission.GetPermission() != v1.Permission_PERMISSION_WON_DEALS_READ || permission.GetAvailability() != want ||
				report.GetImportStreams()[2].GetAvailability() != want || report.GetImportStreams()[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Errorf("report = %v", report)
			}
		})
	}
}
