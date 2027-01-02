package salesforce_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/salesforce"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The calls of a read of opportunities.
const (
	describeOpportunity = "GET /services/data/v66.0/sobjects/Opportunity/describe"
	getOrganization     = "GET /services/data/v66.0/connect/organization"
	moreRecords         = "GET /services/data/v66.0/query/more-200"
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

// stageChanged is when the stage last changed, nil when it never did.
func (o opportunity) stageChanged() any {
	if !o.restaged.IsZero() {
		return stamp(o.restaged)
	}
	name := o.first
	if name == "" && len(o.history) != 0 {
		name = o.history[0].stage
	}
	var changed any
	for _, row := range o.history {
		if row.stage != name {
			changed = stamp(row.at)
		}
		name = row.stage
	}
	return changed
}

var (
	// stages are those the organization lists.
	stages       = []string{"Prospecting", "Qualification", "Closed Won", "Booked", "Closed Lost", "Dropped"}
	wonStages    = map[string]bool{"Closed Won": true, "Booked": true, "Retired Won": true}
	closedStages = map[string]bool{"Closed Won": true, "Booked": true, "Retired Won": true, "Closed Lost": true, "Dropped": true}
)

func at(day int) time.Time { return time.Date(2026, time.December, day, 10, 0, 0, 0, time.UTC) }

func dealID(n int) string { return fmt.Sprintf("006%015d", n) }

func contactID(n int) string { return fmt.Sprintf("003%015d", 1000+n) }

// amountOf is an amount as it is spelled, null for none.
func amountOf(written string) any {
	if written == "" {
		return nil
	}
	return json.RawMessage(written)
}

// crm is an organization with the opportunities. single is its currency when it has only one.
func crm(single string, all ...opportunity) routes {
	fields := list{object{"name": "Id", "type": "id"}, object{"name": "Amount", "type": "currency"}, object{"name": "StageName", "type": "picklist"}}
	if single == "" {
		fields = append(fields, object{"name": "CurrencyIsoCode", "type": "picklist"})
	}
	// Records come in batches of 200, so a long history takes the adapter from one batch to the next.
	var rest list
	batch := func(records list) reply {
		page := object{"records": append(list{}, records[:min(len(records), 200)]...)}
		if len(records) > 200 {
			rest = records[200:]
			page["nextRecordsUrl"] = strings.TrimPrefix(moreRecords, "GET ")
		}
		return reply{body: jsontest.Of(page)}
	}
	return routes{
		describeOpportunity: says(200, jsontest.Of(object{"fields": fields})),
		getOrganization: says(200, jsontest.Of(object{
			"name": "Example", "features": object{"multiCurrency": false, "defaultCurrencyIsoCode": single},
		})),
		moreRecords: func(string, string) reply { return batch(rest) },
		runQuery: func(statement, _ string) reply {
			named := func(id string) bool { return strings.Contains(statement, "'"+id+"'") }
			var records list
			switch {
			case strings.HasSuffix(statement, "LIMIT 1"):
				// What a check of a Connection reads.
			case strings.Contains(statement, "FROM OpportunityStage"):
				for _, name := range stages {
					records = append(records, object{"ApiName": name, "IsWon": wonStages[name], "IsClosed": closedStages[name]})
				}
			case strings.Contains(statement, "FROM OpportunityHistory"):
				for n, opportunity := range all {
					if !named(dealID(n)) {
						continue
					}
					// The order of the answer is not relied on.
					for r, row := range slices.Backward(opportunity.history) {
						records = append(records, object{
							"Id": fmt.Sprintf("008%09d%06d", n, r), "OpportunityId": dealID(n), "StageName": row.stage,
							"Amount": amountOf(row.amount), "CreatedDate": stamp(row.at),
						})
					}
				}
			case strings.Contains(statement, "FROM OpportunityContactRole WHERE IsPrimary = true AND "):
				for n, opportunity := range all {
					if named(dealID(n)) && !opportunity.noRole {
						records = append(records, object{"OpportunityId": dealID(n), "ContactId": contactID(n)})
					}
				}
			case strings.Contains(statement, "FROM Contact "):
				for n, opportunity := range all {
					if !named(contactID(n)) || opportunity.hidden {
						continue
					}
					contact := object{"Id": contactID(n), "Email": nil, "FirstName": "Ada", "LastName": nil}
					if opportunity.email != "" {
						contact["Email"] = opportunity.email
					}
					records = append(records, contact)
				}
			case strings.Contains(statement, "FROM Opportunity "):
				bounds, err := bounds(statement)
				if err != nil {
					return refuses(400, "MALFORMED_QUERY")("", "")
				}
				after := ""
				if match := idAfter.FindStringSubmatch(statement); match != nil {
					after = match[1]
				}
				for n, opportunity := range all {
					now := opportunity.present()
					if dealID(n) <= after || now.at.Before(bounds[">="]) {
						continue
					}
					records = append(records, object{
						"Id": dealID(n), "SystemModstamp": stamp(now.at), "CreatedDate": stamp(opportunity.added()),
						"LastStageChangeDate": opportunity.stageChanged(), "Amount": amountOf(now.amount), "StageName": now.stage,
						"IsWon": wonStages[now.stage], "IsClosed": closedStages[now.stage], "CurrencyIsoCode": opportunity.currency,
					})
				}
			default:
				return refuses(400, "MALFORMED_QUERY")("", "")
			}
			// An answer has the fields that were asked for.
			names, _, _ := strings.Cut(strings.TrimPrefix(statement, "SELECT "), " FROM ")
			for _, record := range records {
				maps.DeleteFunc(record.(object), func(name string, _ any) bool { return !slices.Contains(strings.Split(names, ", "), name) })
			}
			return batch(records)
		},
	}
}

// answering is the organization with another answer to the queries from an object.
func answering(answers routes, object string, answer route) routes {
	rest := answers[runQuery]
	return with(answers, runQuery, func(statement, body string) reply {
		if strings.Contains(statement+" ", " FROM "+object+" ") {
			return answer(statement, body)
		}
		return rest(statement, body)
	})
}

// events are the Events of a read of every page, without the Identify ones.
func events(t *testing.T, executor integrations.Executor) []*v1.EventSourceResult {
	t.Helper()
	var out []*v1.EventSourceResult
	req := request("opportunities")
	for range 20 {
		page := read(t, executor, req)
		require.Nil(t, page.GetIssue())
		out = append(out, lo.FilterMap(page.GetOperations(), func(operation *v1.ImportOperation, _ int) (*v1.EventSourceResult, bool) {
			event := operation.GetEvent()
			return event, event.GetIdentify() == nil
		})...)
		if page.GetComplete() {
			return out
		}
		req.Checkpoint = page.GetCheckpoint()
	}
	require.FailNow(t, "the read does not end")
	return nil
}

// lines are what the Events say, one line each.
func lines(told []*v1.EventSourceResult) []string {
	var out []string
	for _, event := range told {
		track := event.GetTrack()
		line := fmt.Sprintf("%d %s", event.GetOccurredAt().AsTime().Day(), track.GetAction())
		if won := track.GetDealWon(); won != nil {
			line += " won " + won.GetAmount() + " " + won.GetCurrency()
		}
		if track.GetDealLeftWon() != nil {
			line += " left"
		}
		out = append(out, line)
	}
	return out
}

func messages(told []*v1.EventSourceResult) []string {
	return lo.Map(told, func(event *v1.EventSourceResult, _ int) string { return event.GetMessageId() })
}

func TestWonDeals(t *testing.T) {
	for name, limits := range map[string]integrationstest.DealCRM{"several currencies": {}, "one currency": {OneCurrency: true}} {
		t.Run(name, func(t *testing.T) {
			integrationstest.WonDeals(t, limits, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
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
					Provider: salesforce.WithPageOperations(salesforce.New(&http.Client{Transport: &organization{routes: crm(single, deal)}}), 2),
					Read:     request("opportunities"),
				}
			})
		})
	}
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
	each(t, crm("", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
		told := events(t, executor)
		assert.Equal(t, []string{
			"1 Deal Created", "2 Deal Stage Changed", "3 Deal Won won 15000000 USD", "5 Deal Stage Changed",
			"6 Deal Stage Changed left", "7 Deal Lost", "8 Deal Stage Changed", "9 Deal Won won 0.1 USD", "10 Deal Lost left",
		}, lines(told))
		for _, event := range told {
			assert.Equal(t, "ada@example.com", event.GetEmail())
		}
		assert.Empty(t, gocmp.Diff(told, events(t, executor), protocmp.Transform()), "a second read tells something else")
	})
}

func TestAWonOpportunityIsAboutItsPrimaryContact(t *testing.T) {
	deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "100"}, {at(2), "Closed Won", "1.5E7"}}}
	each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
		page := read(t, executor, request("opportunities"))
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 4)
		identify, track := page.GetOperations()[2].GetEvent(), page.GetOperations()[3].GetEvent()
		message, moment := dealID(0)+":008000000000000001", timestamppb.New(at(2))
		assert.Empty(t, gocmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: moment, Email: "ada@example.com",
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
		}, identify, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json")))
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
		assert.Empty(t, gocmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: moment, Email: "ada@example.com",
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Deal Won", Deal: &v1.EventSourceTrack_DealWon{
				DealWon: &v1.DealWon{ExternalId: dealID(0), WonAt: moment, Amount: "15000000", Currency: "USD"},
			}}},
		}, track, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(),
			jsontest.Of(object{"dealId": dealID(0), "stage": "Closed Won", "value": 15000000, "currency": "USD"}))
	})
}

// An amount is written as Salesforce holds it, whatever a float would make of it.
func TestAnAmountStaysExact(t *testing.T) {
	for name, test := range map[string]struct {
		written, want string
		// value is what the Track says of it.
		value object
	}{
		"more digits than a float": {"12345678901234567.89", "12345678901234567.89", object{"value": json.Number("12345678901234567.89")}},
		"an exponent":              {"1.234567890123456789E7", "12345678.90123456789", object{"value": json.Number("12345678.90123456789")}},
		"zero":                     {"0.0", "", object{"value": 0}},
		"none":                     {"", "", object{}},
	} {
		t.Run(name, func(t *testing.T) {
			deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Closed Won", test.written}}}
			each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				told := events(t, executor)
				require.Len(t, told, 1)
				won := told[0].GetTrack().GetDealWon()
				require.NotNil(t, won)
				assert.Equal(t, test.want, won.GetAmount())
				assert.Equal(t, "USD", won.GetCurrency())
				want := object{"dealId": dealID(0), "stage": "Closed Won", "currency": "USD"}
				maps.Copy(want, test.value)
				jsontest.Same(t, told[0].GetTrack().GetPropertiesJson(), jsontest.Of(want))
			})
		})
	}
}

// An organization with several currencies whose user may not see that of an opportunity.
func TestACurrencyIsNotGuessed(t *testing.T) {
	deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Closed Won", "5"}}}
	answers := with(crm("USD", deal), getOrganization, says(200, `{"features":{"multiCurrency":true,"defaultCurrencyIsoCode":"USD"}}`))
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *organization) {
		told := events(t, executor)
		require.Len(t, told, 1)
		assert.Equal(t, "5", told[0].GetTrack().GetDealWon().GetAmount())
		assert.Empty(t, told[0].GetTrack().GetDealWon().GetCurrency())
		jsontest.Same(t, told[0].GetTrack().GetPropertiesJson(), jsontest.Of(object{"dealId": dealID(0), "stage": "Closed Won", "value": 5}))
	})
}

func TestAnOpportunityAboutNobodyIsIgnoredWithItsReason(t *testing.T) {
	won := []revision{{at(1), "Closed Won", "5"}, {at(2), "Closed Lost", "5"}}
	for name, test := range map[string]struct {
		deal   opportunity
		reason string
	}{
		"no role":          {opportunity{history: won, noRole: true}, "the opportunity has no primary contact role"},
		"a hidden one":     {opportunity{history: won, hidden: true}, "the opportunity's primary contact cannot be read"},
		"without an email": {opportunity{history: won}, "the opportunity's primary contact has no email address"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, crm("USD", test.deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				page := read(t, executor, request("opportunities"))
				require.Len(t, page.GetOperations(), 2)
				assert.Equal(t, test.reason, page.GetOperations()[0].GetEvent().GetIgnore().GetReason())
				// That it left Won is told all the same, about nobody.
				left := page.GetOperations()[1].GetEvent()
				assert.Equal(t, dealID(0), left.GetTrack().GetDealLeftWon().GetExternalId())
				assert.Empty(t, left.GetEmail())
				jsontest.Same(t, left.GetTrack().GetPropertiesJson(), jsontest.Of(object{"dealId": dealID(0)}))
			})
		})
	}
}

func TestARoleOfNoContactAsksForNone(t *testing.T) {
	deal := opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"}
	answers := answering(crm("USD", deal), "OpportunityContactRole", says(200, found(object{"OpportunityId": dealID(0), "ContactId": nil})))
	each(t, answers, func(t *testing.T, executor integrations.Executor, org *organization) {
		page := read(t, executor, request("opportunities"))
		require.Len(t, page.GetOperations(), 1)
		assert.Equal(t, "the opportunity's primary contact cannot be read", page.GetOperations()[0].GetEvent().GetIgnore().GetReason())
		for _, statement := range org.statements {
			assert.NotContains(t, statement, "FROM Contact")
		}
	})
}

// More changes than one page holds, in one opportunity and across several, are each told once.
func TestALongHistoryIsSplitBetweenPages(t *testing.T) {
	long := opportunity{email: "ada@example.com"}
	for n := range 601 {
		long.history = append(long.history, revision{at(1).Add(time.Duration(n) * time.Minute), []string{"Qualification", "Closed Won"}[n%2], "1"})
	}
	short := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "1"}}}
	for name, all := range map[string][]opportunity{"first": {long, short}, "second": {short, long}} {
		t.Run(name, func(t *testing.T) {
			each(t, crm("USD", all...), func(t *testing.T, executor integrations.Executor, _ *organization) {
				told := messages(events(t, executor))
				assert.Len(t, told, 602)
				slices.Sort(told)
				assert.Len(t, slices.Compact(told), 602, "a change is told twice")
			})
		})
	}
}

// 120 opportunities changed at one moment, and those already read change again between the pages.
func TestChangedOpportunitiesAreReadWithoutGaps(t *testing.T) {
	from := at(1)
	until := from.Add(time.Hour)
	all := make([]opportunity, 120)
	want := map[string]bool{}
	for n := range all {
		all[n] = opportunity{email: "ada@example.com", history: []revision{{from, "Prospecting", "1"}}}
		want[dealID(n)+":created"] = true
	}
	each(t, nil, func(t *testing.T, executor integrations.Executor, org *organization) {
		moments := slices.Repeat([]time.Time{from.Add(time.Minute)}, len(all))
		org.routes = answering(crm("USD", all...), "Opportunity", changed(moments, dealID, object{"CreatedDate": stamp(from), "StageName": "Prospecting", "Amount": 1}))
		seen := map[string]bool{}
		req := request("opportunities")
		req.Window = period(from, until)
		for number := range 10 {
			page := read(t, executor, req)
			require.Nil(t, page.GetIssue())
			for _, operation := range page.GetOperations() {
				seen[operation.GetEvent().GetMessageId()] = true
			}
			if page.GetComplete() {
				assert.Equal(t, want, seen)
				return
			}
			req.Checkpoint, moments[number] = page.GetCheckpoint(), until
		}
		require.FailNow(t, "the read does not end")
	})
}

func TestWhatStopsAReadOfOpportunities(t *testing.T) {
	deal := opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"}
	// Every object is read after others, so a part of the page is there when it is refused.
	queried := []string{"Opportunity", "OpportunityStage", "OpportunityHistory", "OpportunityContactRole", "Contact"}
	for name, test := range map[string]struct {
		answer route
		want   v1.IssueKind
	}{
		"a hidden field":    {refuses(400, "INVALID_FIELD"), setup},
		"a hidden object":   {refuses(400, "INVALID_TYPE"), denied},
		"the daily limit":   {refuses(403, "REQUEST_LIMIT_EXCEEDED"), throttled},
		"too many requests": {says(429, ``), throttled},
		"a slow query":      {refuses(400, "QUERY_TIMEOUT"), temporarily},
		"an outage":         {says(503, ``), temporarily},
		"no records":        {says(200, `{}`), temporarily},
		"null records":      {says(200, `{"records":null}`), temporarily},
	} {
		for _, object := range queried {
			t.Run(name+" of "+object, func(t *testing.T) {
				each(t, answering(crm("", deal), object, test.answer), func(t *testing.T, executor integrations.Executor, org *organization) {
					assertRefused(t, test.want, read(t, executor, request("opportunities")))
					assert.Contains(t, org.statements[len(org.statements)-1]+" ", " FROM "+object+" ")
				})
			})
		}
	}
	for name, test := range map[string]struct {
		call   string
		answer route
		want   v1.IssueKind
	}{
		"no access to opportunities":    {describeOpportunity, refuses(404, "NOT_FOUND"), denied},
		"a hidden amount":               {describeOpportunity, says(200, `{"fields":[{"name":"StageName","type":"picklist"}]}`), setup},
		"a hidden stage":                {describeOpportunity, says(200, `{"fields":[{"name":"Amount","type":"currency"}]}`), setup},
		"no fields":                     {describeOpportunity, says(200, `{}`), temporarily},
		"an organization of no feature": {getOrganization, says(200, `{}`), temporarily},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(crm("USD", deal), test.call, test.answer), func(t *testing.T, executor integrations.Executor, org *organization) {
				assertRefused(t, test.want, read(t, executor, request("opportunities")))
				assert.Equal(t, test.call, org.calls[len(org.calls)-1])
			})
		})
	}
}

func TestAnAnswerAboutOpportunitiesThatCannotBeReadFails(t *testing.T) {
	deal := opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"}
	row := object{"Id": dealID(0), "SystemModstamp": stamp(at(1)), "CreatedDate": stamp(at(1)), "StageName": "Closed Won"}
	entry := object{"Id": "008000000000000000", "OpportunityId": dealID(0), "StageName": "Closed Won", "CreatedDate": stamp(at(1))}
	edited := func(record object, field string, value any) string {
		return found(json.RawMessage(jsontest.Edit(t, jsontest.Of(record), jsontest.Add("/"+field, value))))
	}
	for name, test := range map[string]struct{ object, body string }{
		"an opportunity of no id":                  {"Opportunity", edited(row, "Id", "' OR Id != '")},
		"an opportunity added at no time":          {"Opportunity", edited(row, "CreatedDate", "yesterday")},
		"a stage changed at no time":               {"Opportunity", edited(row, "LastStageChangeDate", "yesterday")},
		"an opportunity changed at no time":        {"Opportunity", edited(row, "SystemModstamp", "yesterday")},
		"a record of no id":                        {"OpportunityHistory", edited(entry, "Id", "")},
		"a record of no time":                      {"OpportunityHistory", edited(entry, "CreatedDate", "yesterday")},
		"a next batch at another address":          {"OpportunityStage", `{"records":[],"nextRecordsUrl":"https://elsewhere.example.com/query/more"}`},
		"a next batch outside the data API":        {"OpportunityStage", `{"records":[],"nextRecordsUrl":"/query/more-200"}`},
		"a next batch that is no batch of a query": {"OpportunityStage", `{"records":[],"nextRecordsUrl":"/services/data/v66.0/sobjects"}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(crm("USD", deal), test.object, says(200, test.body)), func(t *testing.T, executor integrations.Executor, org *organization) {
				req := request("opportunities")
				req.Window = period(at(1), at(2))
				assertFails(t, executor, req)
				for _, call := range org.calls {
					assert.Contains(t, []string{getToken, describeOpportunity, getOrganization, runQuery}, call)
				}
			})
		})
	}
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
			[]string{"1 Deal Created won 1 USD", "2 Deal Stage Changed", "3 Deal Stage Changed"},
		},
		// The opportunity itself says what the stage it holds means.
		"held still": {
			[]revision{{at(1), "Prospecting", "1"}, {at(2), "Retired Won", "1"}},
			[]string{"1 Deal Created", "2 Deal Won won 1 USD"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			deal := opportunity{email: "ada@example.com", history: test.history}
			each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				assert.Equal(t, test.want, lines(events(t, executor)))
			})
		})
	}
}

// An opportunity that never changed has no history, and may gain one with or without a record of its adding.
func TestAnOpportunityWithoutHistoryIsToldFromItself(t *testing.T) {
	won, open := revision{at(1), "Closed Won", "5"}, revision{at(1), "Prospecting", "5"}
	for name, test := range map[string]struct {
		before revision
		first  string
		after  []revision
		want   []string
	}{
		"added as won, its amount changed": {won, "1 Deal Created won 5 USD", []revision{{at(3), "Closed Won", "7"}}, []string{"1 Deal Created won 7 USD"}},
		"and the adding recorded":          {won, "1 Deal Created won 5 USD", []revision{won, {at(3), "Closed Won", "7"}}, []string{"1 Deal Created won 5 USD"}},
		"added as won, then lost": {won, "1 Deal Created won 5 USD", []revision{{at(3), "Closed Won", "7"}, {at(4), "Closed Lost", "7"}},
			[]string{"1 Deal Created", "3 Deal Stage Changed", "4 Deal Lost left"}},
		"added open, then won": {open, "1 Deal Created", []revision{{at(3), "Closed Won", "5"}}, []string{"1 Deal Created", "3 Deal Won won 5 USD"}},
		"added open, won after other stage": {open, "1 Deal Created", []revision{{at(2), "Qualification", "5"}, {at(3), "Closed Won", "5"}},
			[]string{"1 Deal Created", "2 Deal Stage Changed left", "3 Deal Won won 5 USD"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := opportunity{email: "ada@example.com", created: at(1), now: &test.before}
			after := opportunity{email: "ada@example.com", created: at(1), first: test.before.stage, history: test.after}
			each(t, crm("USD", before), func(t *testing.T, executor integrations.Executor, org *organization) {
				first := events(t, executor)
				assert.Equal(t, []string{test.first}, lines(first))
				org.routes = crm("USD", after)
				later := events(t, executor)
				assert.Equal(t, test.want, lines(later))
				assert.Equal(t, []string{dealID(0) + ":created"}, messages(first))
				require.NotEmpty(t, later)
				assert.Equal(t, dealID(0)+":created", later[0].GetMessageId())
			})
		})
	}
}

func TestAnOpportunityWithoutHistoryHoldsTheStageItIsToldIn(t *testing.T) {
	deal := opportunity{email: "ada@example.com", created: at(1), now: &revision{at(2), "Closed Won", "5"}, restaged: at(2)}
	each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
		assert.Equal(t, []string{"1 Deal Created won 5 USD"}, lines(events(t, executor)))
	})
}

// An opportunity told in part may be gone by the next page, which then starts with another.
func TestThePartToldIsThatOfItsOwnOpportunity(t *testing.T) {
	deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "1"}, {at(2), "Closed Won", "1"}}}
	for name, test := range map[string]struct {
		partial string
		want    int
	}{"its own": {dealID(0), 2}, "another's": {dealID(7), 4}} {
		t.Run(name, func(t *testing.T) {
			each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				req := request("opportunities")
				req.Checkpoint = []byte(jsontest.Of(object{"partial": test.partial, "told": 1}))
				page := read(t, executor, req)
				assert.True(t, page.GetComplete())
				assert.Len(t, page.GetOperations(), test.want)
			})
		})
	}
}

// Salesforce does not say that LastStageChangeDate is the time of the record of that change.
func TestAWinningWithoutARecordOfTheAddingNeedsNoExactStageTime(t *testing.T) {
	for name, apart := range map[string]time.Duration{"a second before": -time.Second, "a second after": time.Second} {
		t.Run(name, func(t *testing.T) {
			deal := opportunity{
				email: "ada@example.com", created: at(1), first: "Prospecting",
				history: []revision{{at(3), "Closed Won", "5"}}, restaged: at(3).Add(apart),
			}
			each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				told := events(t, executor)
				assert.Equal(t, []string{"1 Deal Created", "3 Deal Won won 5 USD"}, lines(told))
				require.NotEmpty(t, told)
				// Nothing tells the stage it was added in.
				jsontest.Same(t, told[0].GetTrack().GetPropertiesJson(), jsontest.Of(object{"dealId": dealID(0), "value": 5, "currency": "USD"}))
			})
		})
	}
}

// What the README says the history cannot tell: added as won without a history, a move to another won stage is a
// winning anew.
func TestAMoveBetweenWonStagesAfterAnUnrecordedAddingIsWonAnew(t *testing.T) {
	deal := opportunity{email: "ada@example.com", created: at(1), now: &revision{at(1), "Closed Won", "5"}}
	moved := opportunity{email: "ada@example.com", created: at(1), first: "Closed Won", history: []revision{{at(3), "Booked", "5"}}}
	each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, org *organization) {
		assert.Equal(t, []string{"1 Deal Created won 5 USD"}, lines(events(t, executor)))
		org.routes = crm("USD", moved)
		assert.Equal(t, []string{"1 Deal Created", "3 Deal Won won 5 USD"}, lines(events(t, executor)))
	})
}

// The order of two records of one second is not told, so the choice between them does not follow the stage the
// opportunity holds by the time of a read.
func TestRecordsOfOneSecondAreReadAlikeEveryTime(t *testing.T) {
	history := []revision{{at(1), "Prospecting", "1"}, {at(2), "Closed Won", "1"}, {at(2), "Qualification", "1"}}
	deal := opportunity{email: "ada@example.com", history: history, now: &revision{at(2), "Closed Won", "1"}}
	moved := opportunity{email: "ada@example.com", history: append(slices.Clone(history), revision{at(3), "Closed Lost", "1"})}
	each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, org *organization) {
		first := events(t, executor)
		assert.Equal(t, []string{"1 Deal Created", "2 Deal Stage Changed"}, lines(first))
		org.routes = crm("USD", moved)
		later := events(t, executor)
		require.Len(t, later, 3)
		assert.Empty(t, gocmp.Diff(first, later[:2], protocmp.Transform()))
	})
}

// A backfill takes what happened before its bound.
func TestABackfillStopsAtItsBound(t *testing.T) {
	deal := opportunity{email: "ada@example.com", history: []revision{{at(1), "Prospecting", "1"}, {at(2), "Closed Won", "1"}, {at(3), "Closed Lost", "1"}}}
	bounded := func(before string) *v1.ReadImportPageRequest {
		req := request("opportunities")
		req.Window = &v1.ImportReadWindow{OccurredBefore: before}
		return req
	}
	each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, org *organization) {
		page := read(t, executor, bounded(at(3).Format(time.RFC3339)))
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 4)
		got := []*v1.EventSourceResult{page.GetOperations()[1].GetEvent(), page.GetOperations()[3].GetEvent()}
		assert.Equal(t, []string{"1 Deal Created", "2 Deal Won won 1 USD"}, lines(got))

		org.calls = nil
		assertRefused(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, read(t, executor, bounded("yesterday")))
		assert.Equal(t, []string{getToken}, org.calls)
	})
}

// A transaction may commit long after it stamped its change.
func TestOpportunitiesAreReadFromAQuarterOfAnHourBefore(t *testing.T) {
	from := at(2)
	for name, test := range map[string]struct {
		before time.Duration
		want   int
	}{
		"a quarter of an hour":           {15 * time.Minute, 2},
		"more than a quarter of an hour": {15*time.Minute + time.Millisecond, 0},
	} {
		t.Run(name, func(t *testing.T) {
			deal := opportunity{email: "ada@example.com", history: []revision{{from.Add(-test.before), "Prospecting", "1"}}}
			each(t, crm("USD", deal), func(t *testing.T, executor integrations.Executor, _ *organization) {
				req := request("opportunities")
				req.Window = period(from, from.Add(time.Hour))
				page := read(t, executor, req)
				assert.Nil(t, page.GetIssue())
				assert.True(t, page.GetComplete())
				assert.Len(t, page.GetOperations(), test.want)
			})
		})
	}
}

// The check asks for the currency as a read does, so that a refusal of it shows there.
func TestARefusedCurrencyIsNamedByTheReadAndTheCheck(t *testing.T) {
	deal := opportunity{history: []revision{{at(1), "Closed Won", "5"}}, email: "ada@example.com"}
	each(t, with(crm("USD", deal), getOrganization, refuses(403, "FUNCTIONALITY_NOT_ENABLED")),
		func(t *testing.T, executor integrations.Executor, _ *organization) {
			assertRefused(t, denied, read(t, executor, request("opportunities")))
			assert.Empty(t, gocmp.Diff(connection(available, 0, unavailable, denied), check(t, executor, app), protocmp.Transform()))
		})
}

// A Connection whose user may not read what tells of a deal keeps its people.
func TestTheCheckSaysWhetherWonDealsCanBeTold(t *testing.T) {
	t.Run("available", func(t *testing.T) {
		each(t, crm(""), func(t *testing.T, executor integrations.Executor, org *organization) {
			assert.Empty(t, gocmp.Diff(connection(available, 0, available, 0), check(t, executor, app), protocmp.Transform()))
			assert.Contains(t, org.statements, "SELECT Id, Amount, StageName, IsWon, IsClosed, CreatedDate, LastStageChangeDate, SystemModstamp, CurrencyIsoCode"+
				" FROM Opportunity LIMIT 1")
		})
	})
	for _, object := range []string{"Opportunity", "OpportunityHistory", "OpportunityContactRole", "OpportunityStage"} {
		t.Run("without "+object, func(t *testing.T) {
			each(t, answering(crm(""), object, refuses(400, "INVALID_TYPE")), func(t *testing.T, executor integrations.Executor, _ *organization) {
				assert.Empty(t, gocmp.Diff(connection(available, 0, unavailable, denied), check(t, executor, app), protocmp.Transform()))
			})
		})
	}
	t.Run("without the name of a contact", func(t *testing.T) {
		answers := answering(crm(""), "Contact", func(statement, _ string) reply {
			if strings.Contains(statement, "FirstName") {
				return refuses(400, "INVALID_FIELD")("", "")
			}
			return reply{body: found()}
		})
		each(t, answers, func(t *testing.T, executor integrations.Executor, _ *organization) {
			assert.Empty(t, gocmp.Diff(connection(available, 0, unavailable, setup), check(t, executor, app), protocmp.Transform()))
		})
	})
}
