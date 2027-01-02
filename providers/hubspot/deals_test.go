package hubspot_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/hubspot"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The calls of a read of deals.
const (
	listDeals        = "GET /crm/objects/2026-09/deals"
	searchDeals      = "POST /crm/objects/2026-09/deals/search"
	batchDeals       = "POST /crm/objects/2026-09/deals/batch/read"
	getPipelines     = "GET /crm/pipelines/2026-09/deals"
	readAssociations = "POST /crm/associations/2026-09/deals/contacts/batch/read"
)

// Stages are told apart by their probability alone: the labels here say the opposite of what some mean.
const pipelines = `{"results":[
	{"label":"Sales","stages":[
		{"id":"open","label":"Closed won","metadata":{"probability":"0.2"}},
		{"id":"later","label":"Negotiation","metadata":{"probability":"0.9"}},
		{"id":"won","label":"Signed","metadata":{"probability":"1.0","isClosed":"true"}},
		{"id":"lost","label":"Gone","metadata":{"probability":"0.0"}},
		{"id":"vague","label":"Unsure","metadata":{}}]},
	{"label":"Renewals","stages":[{"id":"900","label":"Renewed","metadata":{"probability":"1"}},{"id":"901","label":"Ended","metadata":{"probability":"0"}}]}]}`

func day(n int) time.Time { return time.Date(2026, time.December, n, 10, 0, 0, 0, time.UTC) }

// entered is a value of dealstage and when the deal got it.
func entered(stage string, at time.Time) object {
	return object{"value": stage, "timestamp": at.Format(time.RFC3339Nano), "sourceType": "CRM_UI"}
}

// history are the values of dealstage, each got on its day, the newest first.
func history(stages ...string) list {
	out := list{}
	for i, stage := range slices.Backward(stages) {
		out = append(out, entered(stage, day(i+1)))
	}
	return out
}

// dealRow is a deal as a batch read gives it.
func dealRow(id string, properties object, stageHistory list) object {
	return object{"id": id, "properties": properties, "propertiesWithHistory": object{"dealstage": stageHistory}}
}

func results(rows ...any) string { return jsontest.Of(object{"results": append(list{}, rows...)}) }

// oneDeal is an account whose only deal, 7, has the properties and the stage history, and the contact 501.
func oneDeal(properties object, stageHistory list) routes {
	return routes{
		listDeals:        says(200, `{"results":[{"id":"7"}]}`),
		batchDeals:       says(200, results(dealRow("7", properties, stageHistory))),
		getPipelines:     says(200, pipelines),
		readAssociations: says(200, `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":900},{"toObjectId":501}]}]}`),
		readContacts:     says(200, `{"results":[{"id":"501","properties":{"email":"ada@example.com","firstname":"Ada"}}]}`),
		getDetails:       says(200, `{"portalId":42,"companyCurrency":"USD","additionalCurrencies":[]}`),
	}
}

var priced = object{"amount": "12345678901234567.89", "deal_currency_code": "EUR"}

func ofDeals(req *v1.ReadImportPageRequest) { req.StreamId, req.SyncMode = "deals", "backfill" }

func readDeals(t *testing.T, executor integrations.Executor, change func(*v1.ReadImportPageRequest)) *v1.ReadImportPageResponse {
	t.Helper()
	return read(t, executor, func(req *v1.ReadImportPageRequest) {
		ofDeals(req)
		if change != nil {
			change(req)
		}
	})
}

// tracks are the Tracks of a page.
func tracks(t *testing.T, page *v1.ReadImportPageResponse) []*v1.EventSourceResult {
	t.Helper()
	require.Nil(t, page.GetIssue())
	return lo.FilterMap(page.GetOperations(), func(operation *v1.ImportOperation, _ int) (*v1.EventSourceResult, bool) {
		return operation.GetEvent(), operation.GetEvent().GetTrack() != nil
	})
}

// oneWinning is the winning that the only Track of a page tells, beside what the Track says of the deal.
func oneWinning(t *testing.T, page *v1.ReadImportPageResponse) (*v1.DealWon, []byte) {
	t.Helper()
	told := tracks(t, page)
	require.Len(t, told, 1)
	require.NotNil(t, told[0].GetTrack().GetDealWon())
	return told[0].GetTrack().GetDealWon(), told[0].GetTrack().GetPropertiesJson()
}

// told writes each Track as its action, its day and what it says of the deal.
func told(t *testing.T, page *v1.ReadImportPageResponse) []string {
	t.Helper()
	out := []string{}
	for _, event := range tracks(t, page) {
		line := fmt.Sprintf("%s %d", event.GetTrack().GetAction(), event.GetOccurredAt().AsTime().Day())
		if won := event.GetTrack().GetDealWon(); won != nil {
			line += fmt.Sprintf(" winning %d", won.GetWonAt().AsTime().Day())
		}
		if left := event.GetTrack().GetDealLeftWon(); left != nil {
			line += fmt.Sprintf(" left %d", left.GetLeftAt().AsTime().Day())
		}
		out = append(out, line)
	}
	return out
}

func TestTheStageHistoryTellsWhatHappened(t *testing.T) {
	// long is a history of as many values as HubSpot keeps, or of fewer.
	long := func(values int) []string {
		return lo.Times(values, func(n int) string { return []string{"won", "900"}[n%2] })
	}
	var moved []string
	for n := 2; n <= 20; n++ {
		moved = append(moved, fmt.Sprintf("Deal Stage Changed %d", n))
	}
	for name, test := range map[string]struct {
		history list
		want    []string
	}{
		"never won":         {history("open", "later"), []string{"Deal Created 1", "Deal Stage Changed 2"}},
		"won":               {history("open", "won"), []string{"Deal Created 1", "Deal Won 2 winning 2"}},
		"added as won":      {history("won"), []string{"Deal Created 1 winning 1"}},
		"added as lost":     {history("lost"), []string{"Deal Created 1"}},
		"lost":              {history("open", "lost"), []string{"Deal Created 1", "Deal Lost 2"}},
		"of no probability": {history("open", "vague"), []string{"Deal Created 1", "Deal Stage Changed 2"}},
		"moved between won": {history("open", "won", "900", "won"),
			[]string{"Deal Created 1", "Deal Won 2 winning 2", "Deal Stage Changed 3", "Deal Stage Changed 4"}},
		"moved between lost": {history("open", "lost", "901"), []string{"Deal Created 1", "Deal Lost 2", "Deal Stage Changed 3"}},
		"reopened":           {history("won", "open"), []string{"Deal Created 1 winning 1", "Deal Stage Changed 2 left 2"}},
		"won, then lost":     {history("open", "900", "lost"), []string{"Deal Created 1", "Deal Won 2 winning 2", "Deal Lost 3 left 3"}},
		"won again": {history("open", "won", "open", "900"),
			[]string{"Deal Created 1", "Deal Won 2 winning 2", "Deal Stage Changed 3 left 3", "Deal Won 4 winning 4"}},
		"a value written twice": {history("open", "won", "won"), []string{"Deal Created 1", "Deal Won 2 winning 2"}},
		// A moment names a change, so it has one.
		"two values of one moment": {list{entered("open", day(1)), entered("won", day(2)), entered("lost", day(2))},
			[]string{"Deal Created 1", "Deal Won 2 winning 2"}},
		"a value of no moment": {list{entered("open", day(1)), object{"value": "won"}}, []string{"Deal Stage Changed 1"}},
		// A removed stage says nothing, so the winnings on both sides of it are one.
		"a removed stage between won": {history("won", "removed", "900"), []string{"Deal Created 1 winning 1", "Deal Stage Changed 3"}},
		"a removed stage first":       {history("removed", "won"), []string{"Deal Stage Changed 2"}},
		// The deal may have been won in the removed stage long before.
		"a won stage after a removed one": {history("open", "removed", "won"), []string{"Deal Created 1", "Deal Stage Changed 3"}},
		"left Won over a removed stage":   {history("won", "removed", "open"), []string{"Deal Created 1 winning 1", "Deal Stage Changed 3 left 3"}},
		// The removed stage may have been a won one.
		"an open stage after a removed one": {history("open", "removed", "open"), []string{"Deal Created 1", "Deal Stage Changed 3 left 3"}},
		// What came before the oldest of 20 values is unknown, so the winning it may be part of is not told again.
		"a full history":                      {history(long(20)...), moved},
		"a full history from a removed stage": {history(append([]string{"removed"}, long(19)...)...), moved},
		"a history almost full":               {history(long(19)...), append([]string{"Deal Created 1 winning 1"}, moved[:18]...)},
		"a full history of a deal that left Won": {history(append(long(19), "open")...),
			append(slices.Clone(moved[:18]), "Deal Stage Changed 20 left 20")},
		"no history": {history(), []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneDeal(priced, test.history), func(t *testing.T, executor integrations.Executor, _ *account) {
				page := readDeals(t, executor, nil)
				assert.Equal(t, test.want, told(t, page))
				assert.True(t, page.GetComplete())
			})
		})
	}
}

// A later read holds the earlier changes unchanged, so the caller knows them, in whatever order HubSpot gives them.
func TestAChangeKeepsItsNameAtEveryRead(t *testing.T) {
	each(t, oneDeal(priced, history("open", "won")), func(t *testing.T, executor integrations.Executor, hub *account) {
		first := tracks(t, readDeals(t, executor, nil))
		require.Len(t, first, 2)
		assert.Empty(t, cmp.Diff(first, tracks(t, readDeals(t, executor, nil)), protocmp.Transform()))

		oldestFirst := history("open", "won", "900", "open")
		slices.Reverse(oldestFirst)
		hub.routes = oneDeal(priced, oldestFirst)
		later := tracks(t, readDeals(t, executor, nil))
		require.Len(t, later, 4)
		assert.Empty(t, cmp.Diff(first, later[:2], protocmp.Transform()))
		ids := lo.SliceToMap(later, func(event *v1.EventSourceResult) (string, bool) { return event.GetMessageId(), true })
		assert.Len(t, ids, 4)
		assert.Equal(t, "7", later[3].GetTrack().GetDealLeftWon().GetExternalId())
	})
}

func TestAWonDealIsAboutItsContact(t *testing.T) {
	each(t, oneDeal(priced, history("open", "won")), func(t *testing.T, executor integrations.Executor, hub *account) {
		page := readDeals(t, executor, nil)
		assert.True(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 4)
		identify, track := page.GetOperations()[2].GetEvent(), page.GetOperations()[3].GetEvent()
		at := timestamppb.New(day(2))
		assert.Empty(t, cmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.GetMessageId(), OccurredAt: at, Email: "ada@example.com",
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
		}, identify, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json")))
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
		assert.Empty(t, cmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: track.GetMessageId(), OccurredAt: at, Email: "ada@example.com",
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Deal Won", Deal: &v1.EventSourceTrack_DealWon{
				DealWon: &v1.DealWon{ExternalId: "7", WonAt: at, Amount: "12345678901234567.89", Currency: "EUR"},
			}}},
		}, track, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(),
			`{"currency":"EUR","dealId":"7","pipeline":"Sales","stage":"Signed","value":12345678901234567.89}`)
		assert.NotEmpty(t, track.GetMessageId())

		assert.Equal(t, []string{listDeals, getPipelines, batchDeals, readAssociations, readContacts}, hub.calls)
		jsontest.Same(t, hub.bodyOf(t, batchDeals),
			`{"inputs":[{"id":"7"}],"properties":["amount","deal_currency_code","dealstage"],"propertiesWithHistory":["dealstage"]}`)
		jsontest.Same(t, hub.bodyOf(t, readAssociations), `{"inputs":[{"id":"7"}]}`)
		jsontest.Same(t, hub.bodyOf(t, readContacts), `{"inputs":[{"id":"501"}],"properties":["email","firstname","lastname"]}`)
	})
}

func TestTheAmountAndTheCurrency(t *testing.T) {
	const (
		one     = `{"companyCurrency":"USD","additionalCurrencies":[]}`
		several = `{"companyCurrency":"USD","additionalCurrencies":["EUR"]}`
	)
	for name, test := range map[string]struct {
		properties       object
		details          string
		amount, currency string
		// told is what the Track says beside the deal's id and stage.
		told object
	}{
		"the deal's own": {object{"amount": "10.50", "deal_currency_code": "GBP"}, several, "10.50", "GBP",
			object{"value": json.Number("10.50"), "currency": "GBP"}},
		"an account of one currency": {object{"amount": "10", "deal_currency_code": nil}, one, "10", "USD", object{"value": 10, "currency": "USD"}},
		"none named among several":   {object{"amount": "10"}, several, "10", "", object{"value": 10}},
		"no amount":                  {object{"amount": nil, "deal_currency_code": "EUR"}, one, "", "EUR", object{"currency": "EUR"}},
		"a zero amount of a deal not priced": {object{"amount": "0", "deal_currency_code": "EUR"}, one, "", "EUR",
			object{"value": 0, "currency": "EUR"}},
	} {
		t.Run(name, func(t *testing.T) {
			answers := with(oneDeal(test.properties, history("won")), getDetails, 200, test.details)
			each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
				won, properties := oneWinning(t, readDeals(t, executor, nil))
				assert.Equal(t, test.amount, won.GetAmount())
				assert.Equal(t, test.currency, won.GetCurrency())
				want := object{"dealId": "7", "pipeline": "Sales", "stage": "Signed"}
				maps.Copy(want, test.told)
				jsontest.Same(t, properties, jsontest.Of(want))
			})
		})
	}
}

func TestADealWithoutAContactToName(t *testing.T) {
	for name, test := range map[string]struct {
		call, body, reason string
	}{
		"no contact":   {readAssociations, `{"results":[],"errors":[{"category":"OBJECT_NOT_FOUND"}]}`, "the deal has no contact"},
		"no email":     {readContacts, `{"results":[{"id":"501","properties":{"email":null}}]}`, "the deal's contact has no email address"},
		"gone contact": {readContacts, `{"results":[]}`, "the deal has no contact"},
	} {
		t.Run(name, func(t *testing.T) {
			answers := with(oneDeal(priced, history("open", "won", "open")), test.call, 207, test.body)
			each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
				page := readDeals(t, executor, nil)
				require.Len(t, page.GetOperations(), 2)
				assert.Equal(t, test.reason, page.GetOperations()[0].GetEvent().GetIgnore().GetReason())
				// That the deal is not won any more is told all the same, about nobody.
				assert.Equal(t, []string{"Deal Stage Changed 3 left 3"}, told(t, page))
				assert.Empty(t, page.GetOperations()[1].GetEvent().GetEmail())
			})
		})
	}
}

func TestADealIgnoredForItsContactIsNamedOnce(t *testing.T) {
	hubspot.SetMovesPerPage(t, 1)
	answers := with(oneDeal(priced, history("won", "open", "won", "open")), readContacts, 200, `{"results":[]}`)
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
		first := readDeals(t, executor, nil)
		assert.Len(t, first.GetOperations(), 2)
		assert.Equal(t, []string{"Deal Stage Changed 2 left 2"}, told(t, first))
		require.NotEmpty(t, first.GetCheckpoint())
		second := readDeals(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint = first.GetCheckpoint() })
		assert.Len(t, second.GetOperations(), 1)
		assert.Equal(t, []string{"Deal Stage Changed 4 left 4"}, told(t, second))
		assert.True(t, second.GetComplete())
	})
}

func TestADealOfNoContactAndNoChangeIsNotNamed(t *testing.T) {
	answers := with(oneDeal(priced, history("won")), readContacts, 200, `{"results":[]}`)
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
		page := readDeals(t, executor, func(req *v1.ReadImportPageRequest) {
			req.Window = &v1.ImportReadWindow{OccurredBefore: day(1).Format(time.RFC3339)}
		})
		assert.Nil(t, page.GetIssue())
		assert.True(t, page.GetComplete())
		assert.Empty(t, page.GetOperations())
	})
}

// Full histories hold more moves than a page takes, so the read goes on within its deals.
func TestTheMovesOfAPageOfDealsSpanPages(t *testing.T) {
	const deals, moves = 25, 20
	stages := lo.Times(moves, func(i int) string { return []string{"open", "won"}[i%2] })
	listed := lo.Times(deals, func(id int) any { return object{"id": strconv.Itoa(id + 1)} })
	// of answers a batch read with a row for each id it is asked for.
	of := func(row func(id string) object) func(url.Values, string) reply {
		return func(_ url.Values, body string) reply {
			var asked struct{ Inputs []struct{ ID string } }
			_ = json.Unmarshal([]byte(body), &asked)
			rows := lo.Map(asked.Inputs, func(input struct{ ID string }, _ int) any { return row(input.ID) })
			return reply{body: results(rows...)}
		}
	}
	answers := oneDeal(priced, nil)
	answers[listDeals] = func(query url.Values, _ string) reply {
		if query.Get("after") == "26" {
			return reply{body: `{"results":[]}`}
		}
		return reply{body: jsontest.Of(object{"results": listed, "paging": object{"next": object{"after": "26"}}})}
	}
	answers[batchDeals] = of(func(id string) object { return dealRow(id, priced, history(stages...)) })
	answers[readAssociations] = of(func(id string) object {
		return object{"from": object{"id": id}, "to": list{object{"toObjectId": 501}}}
	})
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		seen := map[string]bool{}
		var sizes []int
		var checkpoint []byte
		for range 10 {
			page := readDeals(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint = checkpoint })
			told := tracks(t, page)
			sizes = append(sizes, len(told))
			for _, event := range told {
				assert.NotContains(t, seen, event.GetMessageId(), "told twice")
				seen[event.GetMessageId()] = true
			}
			if page.GetComplete() {
				// The oldest of each deal's 20 values says nothing.
				assert.Len(t, seen, deals*(moves-1))
				assert.Equal(t, []int{200, 200, 75, 0}, sizes)
				assert.Equal(t, 2, count(hub.calls, listDeals))
				// The deals share a contact, who is asked for once.
				jsontest.Same(t, []byte(hub.bodies[slices.Index(hub.calls, readContacts)]),
					`{"inputs":[{"id":"501"}],"properties":["email","firstname","lastname"]}`)
				return
			}
			checkpoint = page.GetCheckpoint()
		}
		require.FailNow(t, "the read does not end")
	})
}

func TestChangedDealsAreSearchedByTheirModification(t *testing.T) {
	answers := with(oneDeal(priced, history("won")), searchDeals, 200, `{"results":[{"id":"7"}]}`)
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		page := readDeals(t, executor, ofPeriod)
		assert.True(t, page.GetComplete())
		assert.Len(t, tracks(t, page), 1)
		jsontest.Same(t, hub.bodyOf(t, searchDeals), search("hs_lastmodifieddate"))
		assert.NotContains(t, hub.calls, listDeals)
	})
}

// A failure that passes makes the read come again, and a refusal stops it: no page is returned in part.
func TestAFailedReadOfDeals(t *testing.T) {
	const later = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	calls := []string{listDeals, getPipelines, batchDeals, getDetails, readAssociations, readContacts}
	for name, test := range map[string]struct {
		reply reply
		want  v1.IssueKind
	}{
		"401":            {reply{401, `{}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"403":            {reply{403, `{}`}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"408":            {reply{408, `{}`}, later},
		"429":            {reply{429, `{}`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"500":            {reply{500, `{}`}, later},
		"504":            {reply{504, `{}`}, later},
		"without a list": {reply{200, `{}`}, later},
		"of a null list": {reply{200, `{"results":null,"additionalCurrencies":null}`}, later},
	} {
		for i, call := range calls {
			t.Run(name+" of "+call, func(t *testing.T) {
				answers := with(oneDeal(object{"amount": "10"}, history("won")), call, test.reply.status, test.reply.body)
				each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
					assertRefused(t, test.want, readDeals(t, executor, nil))
					assert.Equal(t, calls[:i+1], hub.calls)
				})
			})
		}
	}
}

// A part that is missing from a record of a list would lose the events of the deal for good.
func TestADealReadInPartIsReadAgain(t *testing.T) {
	deal := dealRow("7", object{"amount": "10", "deal_currency_code": "EUR", "dealstage": "won"}, history("won"))
	for name, test := range map[string]struct {
		call, body string
	}{
		"a pipeline without stages":     {getPipelines, jsontest.Edit(t, pipelines, jsontest.Remove("/results/0/stages"))},
		"a pipeline of null stages":     {getPipelines, jsontest.Edit(t, pipelines, jsontest.Replace("/results/0/stages", nil))},
		"a deal without its contacts":   {readAssociations, `{"results":[{"from":{"id":"7"}}]}`},
		"a deal of null contacts":       {readAssociations, `{"results":[{"from":{"id":"7"},"to":null}]}`},
		"a deal without any history":    {batchDeals, jsontest.Edit(t, results(deal), jsontest.Remove("/results/0/propertiesWithHistory"))},
		"a deal without that of stages": {batchDeals, jsontest.Edit(t, results(deal), jsontest.Remove("/results/0/propertiesWithHistory/dealstage"))},
		"a deal of an empty history":    {batchDeals, jsontest.Edit(t, results(deal), jsontest.Replace("/results/0/propertiesWithHistory/dealstage", list{}))},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, with(oneDeal(priced, history("won")), test.call, 200, test.body), func(t *testing.T, executor integrations.Executor, _ *account) {
				assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, readDeals(t, executor, nil))
			})
		})
	}
}

func TestADealOfNoStageTellsNothing(t *testing.T) {
	each(t, oneDeal(object{"amount": "10", "deal_currency_code": "EUR", "dealstage": nil}, list{}), func(t *testing.T, executor integrations.Executor, _ *account) {
		page := readDeals(t, executor, nil)
		assert.True(t, page.GetComplete())
		assert.Empty(t, tracks(t, page))
	})
}

// The stream is held to the contract of every CRM's won deals. A deal is added in the open stage and moved.
func TestWonDeals(t *testing.T) {
	hubspot.SetMovesPerPage(t, 1)
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(_ *testing.T, deal integrationstest.DealHistory) integrationstest.DealReport {
		entries := list{entered("open", day(1))}
		for _, move := range slices.Concat(deal.Moves, deal.Later) {
			stage := "later"
			switch {
			case move.Won && move.Elsewhere:
				stage = "900"
			case move.Won:
				stage = "won"
			}
			entries = append(entries, entered(stage, move.At))
		}
		slices.Reverse(entries)
		answers := with(oneDeal(object{"amount": deal.Amount, "deal_currency_code": deal.Currency}, entries),
			getDetails, 200, `{"companyCurrency":"USD","additionalCurrencies":["EUR"]}`)
		if deal.Nobody {
			answers = with(answers, readAssociations, 207, `{"results":[]}`)
		}
		request := contactsRequest()
		ofDeals(request)
		return integrationstest.DealReport{
			Provider: hubspot.New(&http.Client{Transport: &account{routes: answers, key: "example-key"}}), Read: request,
		}
	})
}

// A batch read that could not read some records for now is made again: a deal read without its contact would
// lose its winning for good. A record that is gone is not waited for.
func TestAPartOfABatchThatCouldNotBeRead(t *testing.T) {
	// failed is the answer of a call with an error beside its rows.
	failed := func(t *testing.T, answers routes, call, category string) routes {
		t.Helper()
		whole := answers[call](nil, "").body
		return with(answers, call, 207, jsontest.Edit(t, whole, jsontest.Add("/errors", list{object{"category": category}})))
	}
	for _, call := range []string{batchDeals, readAssociations, readContacts} {
		t.Run("for now: "+call, func(t *testing.T) {
			each(t, failed(t, oneDeal(priced, history("won")), call, "INTERNAL_ERROR"), func(t *testing.T, executor integrations.Executor, _ *account) {
				assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, readDeals(t, executor, nil))
			})
		})
		t.Run("gone: "+call, func(t *testing.T) {
			each(t, failed(t, oneDeal(priced, history("won")), call, "OBJECT_NOT_FOUND"), func(t *testing.T, executor integrations.Executor, _ *account) {
				assert.Equal(t, []string{"Deal Created 1 winning 1"}, told(t, readDeals(t, executor, nil)))
			})
		})
	}
	t.Run("contacts of an import", func(t *testing.T) {
		answers := failed(t, oneContact(object{"email": "ada@example.com"}), readContacts, "INTERNAL_ERROR")
		each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
			assertRefused(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, read(t, executor, nil))
		})
	})
}

func TestADealDeletedSinceItWasListedIsLeftOut(t *testing.T) {
	answers := with(oneDeal(priced, history("won")), listDeals, 200, `{"results":[{"id":"6"},{"id":"7"}]}`)
	each(t, answers, func(t *testing.T, executor integrations.Executor, _ *account) {
		page := readDeals(t, executor, nil)
		assert.True(t, page.GetComplete())
		assert.Len(t, page.GetOperations(), 2)
		assert.Equal(t, []string{"Deal Created 1 winning 1"}, told(t, page))
	})
}

func TestTheContactWithTheLowestIDOfEveryPageIsChosen(t *testing.T) {
	answers := oneDeal(priced, history("won"))
	answers[readAssociations] = func(_ url.Values, body string) reply {
		var asked struct{ Inputs []struct{ After string } }
		_ = json.Unmarshal([]byte(body), &asked)
		if len(asked.Inputs) == 1 && asked.Inputs[0].After == "next" {
			return reply{body: `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":501},{"toObjectId":1000},{"toObjectId":0}]}]}`}
		}
		return reply{body: `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":900}],"paging":{"next":{"after":"next"}}}]}`}
	}
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		got := tracks(t, readDeals(t, executor, nil))
		require.Len(t, got, 1)
		assert.Equal(t, "ada@example.com", got[0].GetEmail())
		assert.Equal(t, []string{listDeals, getPipelines, batchDeals, readAssociations, readAssociations, readContacts}, hub.calls)
		jsontest.Same(t, []byte(hub.bodies[4]), `{"inputs":[{"id":"7","after":"next"}]}`)
		jsontest.Same(t, hub.bodyOf(t, readContacts), `{"inputs":[{"id":"501"}],"properties":["email","firstname","lastname"]}`)
	})
}

func TestAssociationsThatDoNotMoveOnFailTheRead(t *testing.T) {
	answers := with(oneDeal(priced, history("won")), readAssociations, 200,
		`{"results":[{"from":{"id":"7"},"to":[{"toObjectId":900}],"paging":{"next":{"after":"next"}}}]}`)
	each(t, answers, func(t *testing.T, executor integrations.Executor, hub *account) {
		request := contactsRequest()
		ofDeals(request)
		_, err := executor.ReadImportPage(t.Context(), request)
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{listDeals, getPipelines, batchDeals, readAssociations, readAssociations}, hub.calls)
	})
}

func TestDealsAreReadUpToTheBound(t *testing.T) {
	each(t, oneDeal(priced, history("open", "won", "open")), func(t *testing.T, executor integrations.Executor, _ *account) {
		page := readDeals(t, executor, func(req *v1.ReadImportPageRequest) {
			req.Window = &v1.ImportReadWindow{OccurredBefore: day(2).Format(time.RFC3339)}
		})
		assert.Equal(t, []string{"Deal Created 1"}, told(t, page))
	})
}

func TestAReadOfDealsThatCannotBeAskedFor(t *testing.T) {
	for name, change := range map[string]func(*v1.ReadImportPageRequest){
		"a bound that is no time": func(req *v1.ReadImportPageRequest) { req.Window = &v1.ImportReadWindow{OccurredBefore: "yesterday"} },
		"another's checkpoint":    func(req *v1.ReadImportPageRequest) { req.Checkpoint = []byte("after") },
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneDeal(priced, history("won")), func(t *testing.T, executor integrations.Executor, hub *account) {
				assertRefused(t, v1.IssueKind_ISSUE_KIND_UNSUPPORTED, readDeals(t, executor, change))
				assert.Empty(t, hub.calls)
			})
		})
	}
}
