package hubspot_test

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
	"github.com/getsphericon/integrations/providers/hubspot"
	"google.golang.org/protobuf/proto"
)

const (
	dealsPath        = "/crm/objects/2026-09/deals"
	pipelinesPath    = "/crm/pipelines/2026-09/deals"
	associationsPath = "/crm/associations/2026-09/deals/contacts/batch/read"
)

// Stages are told apart by their probability alone: the labels here say the opposite of what some mean.
const pipelines = `{"results":[
	{"label":"Sales","stages":[
		{"id":"open","label":"Closed won","metadata":{"probability":"0.2"}},
		{"id":"later","label":"Negotiation","metadata":{"probability":"0.9"}},
		{"id":"won","label":"Signed","metadata":{"probability":"1.0","isClosed":"true"}},
		{"id":"lost","label":"Gone","metadata":{"probability":"0.0"}}]},
	{"label":"Renewals","stages":[{"id":"900","label":"Renewed","metadata":{"probability":"1"}}]}]}`

func day(n int) time.Time { return time.Date(2026, time.December, n, 10, 0, 0, 0, time.UTC) }

// history are the values of dealstage, each got on its day, the newest first.
func history(stages ...string) string {
	var out []string
	for i, stage := range slices.Backward(stages) {
		if stage != "" {
			out = append(out, fmt.Sprintf(`{"value":%q,"timestamp":%q,"sourceType":"CRM_UI"}`, stage, day(i+1).Format(time.RFC3339Nano)))
		}
	}
	return "[" + strings.Join(out, ",") + "]"
}

// oneDeal is an account whose only deal, 7, has the properties and the stage history, and the contact 501.
func oneDeal(properties, stageHistory string) account {
	return account{
		dealsPath: says(200, `{"results":[{"id":"7"}]}`),
		dealsPath + "/batch/read": says(200, `{"results":[{"id":"7","properties":`+properties+`,"propertiesWithHistory":{"dealstage":`+
			stageHistory+`}}]}`),
		pipelinesPath:                   says(200, pipelines),
		associationsPath:                says(200, `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":900},{"toObjectId":501}]}]}`),
		contactsPath + "/batch/read":    says(200, `{"results":[{"id":"501","properties":{"email":"ada@example.com","firstname":"Ada"}}]}`),
		"/account-info/2026-09/details": says(200, `{"portalId":42,"companyCurrency":"USD","additionalCurrencies":[]}`),
	}
}

const priced = `{"amount":"12345678901234567.89","deal_currency_code":"EUR"}`

func readDeals(t *testing.T, executor integrations.Executor, change func(*v1.ReadImportPageRequest)) *v1.ReadImportPageResponse {
	t.Helper()
	return read(t, executor, func(req *v1.ReadImportPageRequest) {
		req.StreamId, req.SyncMode = "deals", "backfill"
		if change != nil {
			change(req)
		}
	})
}

// tracks are the Tracks of a page.
func tracks(t *testing.T, page *v1.ReadImportPageResponse) []*v1.EventSourceResult {
	t.Helper()
	if page.GetIssue() != nil {
		t.Fatalf("issue = %v", page.GetIssue())
	}
	var out []*v1.EventSourceResult
	for _, operation := range page.GetOperations() {
		if operation.GetEvent().GetTrack() != nil {
			out = append(out, operation.GetEvent())
		}
	}
	return out
}

// told writes each Track as its action, its day and what it says of the deal.
func told(t *testing.T, page *v1.ReadImportPageResponse) string {
	t.Helper()
	var out []string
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
	return strings.Join(out, "; ")
}

func TestTheStageHistoryTellsWhatHappened(t *testing.T) {
	long := func(first ...string) []string {
		for len(first) < 20 {
			first = append(first, []string{"won", "900"}[len(first)%2])
		}
		return first
	}
	var moved []string
	for n := 2; n <= 20; n++ {
		moved = append(moved, fmt.Sprintf("Deal Stage Changed %d", n))
	}
	for name, test := range map[string]struct {
		stages []string
		want   string
	}{
		"never won":         {[]string{"open", "later"}, "Deal Created 1; Deal Stage Changed 2"},
		"won":               {[]string{"open", "won"}, "Deal Created 1; Deal Won 2 winning 2"},
		"added as won":      {[]string{"won"}, "Deal Created 1 winning 1"},
		"added as lost":     {[]string{"lost"}, "Deal Created 1"},
		"lost":              {[]string{"open", "lost"}, "Deal Created 1; Deal Lost 2"},
		"moved between won": {[]string{"open", "won", "900", "won"}, "Deal Created 1; Deal Won 2 winning 2; Deal Stage Changed 3; Deal Stage Changed 4"},
		"reopened":          {[]string{"won", "open"}, "Deal Created 1 winning 1; Deal Stage Changed 2 left 2"},
		"won, then lost":    {[]string{"open", "900", "lost"}, "Deal Created 1; Deal Won 2 winning 2; Deal Lost 3 left 3"},
		"won again": {[]string{"open", "won", "open", "900"},
			"Deal Created 1; Deal Won 2 winning 2; Deal Stage Changed 3 left 3; Deal Won 4 winning 4"},
		"a value written twice": {[]string{"open", "won", "won"}, "Deal Created 1; Deal Won 2 winning 2"},
		// A removed stage says nothing, so the winnings on both sides of it are one.
		"a removed stage between won": {[]string{"won", "removed", "900"}, "Deal Created 1 winning 1; Deal Stage Changed 3"},
		"a removed stage first":       {[]string{"removed", "won"}, "Deal Stage Changed 2"},
		// The deal may have been won in the removed stage long before.
		"a won stage after a removed one": {[]string{"open", "removed", "won"}, "Deal Created 1; Deal Stage Changed 3"},
		"left Won over a removed stage":   {[]string{"won", "removed", "open"}, "Deal Created 1 winning 1; Deal Stage Changed 3 left 3"},
		// The removed stage may have been a won one.
		"an open stage after a removed one": {[]string{"open", "removed", "open"}, "Deal Created 1; Deal Stage Changed 3 left 3"},
		// What came before the oldest of 20 values is unknown, so the winning it may be part of is not told again.
		"a full history": {long(), strings.Join(moved, "; ")},
		"a full history of a deal that left Won": {append(long()[:19], "open"),
			strings.Join(moved[:18], "; ") + "; Deal Stage Changed 20 left 20"},
		"no history": {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneDeal(priced, history(test.stages...)), func(t *testing.T, executor integrations.Executor) {
				if got := told(t, readDeals(t, executor, nil)); got != test.want {
					t.Errorf("told %q, want %q", got, test.want)
				}
			})
		})
	}
}

// A later read holds the earlier changes unchanged, so the caller knows them, in whatever order HubSpot gives them.
func TestAChangeKeepsItsNameAtEveryRead(t *testing.T) {
	var first []*v1.EventSourceResult
	each(t, oneDeal(priced, history("open", "won")), func(t *testing.T, executor integrations.Executor) {
		first = tracks(t, readDeals(t, executor, nil))
		if again := tracks(t, readDeals(t, executor, nil)); !slices.EqualFunc(first, again, func(a, b *v1.EventSourceResult) bool { return proto.Equal(a, b) }) {
			t.Errorf("read twice: %v and %v", first, again)
		}
	})
	oldestFirst := `[{"value":"open","timestamp":"2026-12-01T10:00:00Z"},{"value":"won","timestamp":"2026-12-02T10:00:00Z"},
		{"value":"900","timestamp":"2026-12-03T10:00:00Z"},{"value":"open","timestamp":"2026-12-04T10:00:00Z"}]`
	each(t, oneDeal(priced, oldestFirst), func(t *testing.T, executor integrations.Executor) {
		later := tracks(t, readDeals(t, executor, nil))
		if len(later) != 4 || later[1].GetMessageId() != first[1].GetMessageId() || !proto.Equal(later[1].GetTrack().GetDealWon(), first[1].GetTrack().GetDealWon()) {
			t.Fatalf("later = %v", later)
		}
		ids := map[string]bool{}
		for _, event := range later {
			ids[event.GetMessageId()] = true
		}
		if len(ids) != 4 || later[3].GetTrack().GetDealLeftWon().GetExternalId() != "7" {
			t.Errorf("later = %v", later)
		}
	})
}

func TestAWonDealIsAboutItsContact(t *testing.T) {
	each(t, oneDeal(priced, history("open", "won")), func(t *testing.T, executor integrations.Executor) {
		page := readDeals(t, executor, nil)
		if !page.GetComplete() || len(page.GetOperations()) != 4 {
			t.Fatalf("page = %v", page)
		}
		identify, track := page.GetOperations()[2].GetEvent(), page.GetOperations()[3].GetEvent()
		if identify.GetMessageId() != track.GetMessageId() || track.GetEmail() != "ada@example.com" ||
			string(identify.GetIdentify().GetTraitsJson()) != `{"email":"ada@example.com","firstName":"Ada"}` {
			t.Errorf("identify = %v", identify)
		}
		const want = `{"currency":"EUR","dealId":"7","pipeline":"Sales","stage":"Signed","value":12345678901234567.89}`
		if string(track.GetTrack().GetPropertiesJson()) != want {
			t.Errorf("properties = %s", track.GetTrack().GetPropertiesJson())
		}
		won := track.GetTrack().GetDealWon()
		if won.GetExternalId() != "7" || won.GetAmount() != "12345678901234567.89" || won.GetCurrency() != "EUR" || !won.GetWonAt().AsTime().Equal(day(2)) {
			t.Errorf("won = %v", won)
		}
	})
}

func TestTheAmountAndTheCurrency(t *testing.T) {
	const several = `{"companyCurrency":"USD","additionalCurrencies":["EUR"]}`
	for name, test := range map[string]struct{ properties, details, amount, currency string }{
		"the deal's own":                     {`{"amount":"10.50","deal_currency_code":"GBP"}`, several, "10.50", "GBP"},
		"an account of one currency":         {`{"amount":"10","deal_currency_code":null}`, "", "10", "USD"},
		"none named among several":           {`{"amount":"10"}`, several, "10", ""},
		"no amount":                          {`{"amount":null,"deal_currency_code":"EUR"}`, "", "", "EUR"},
		"a zero amount of a deal not priced": {`{"amount":"0","deal_currency_code":"EUR"}`, "", "", "EUR"},
	} {
		t.Run(name, func(t *testing.T) {
			hub := oneDeal(test.properties, history("won"))
			if test.details != "" {
				hub["/account-info/2026-09/details"] = says(200, test.details)
			}
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				won := tracks(t, readDeals(t, executor, nil))[0].GetTrack().GetDealWon()
				if won.GetAmount() != test.amount || won.GetCurrency() != test.currency {
					t.Errorf("won = %v", won)
				}
			})
		})
	}
}

func TestADealWithoutAContactToName(t *testing.T) {
	for name, test := range map[string]struct{ associations, contacts, reason string }{
		"no contact":   {`{"results":[],"errors":[{"category":"OBJECT_NOT_FOUND"}]}`, `{"results":[]}`, "the deal has no contact"},
		"no email":     {"", `{"results":[{"id":"501","properties":{"email":null}}]}`, "the deal's contact has no email address"},
		"gone contact": {"", `{"results":[]}`, "the deal has no contact"},
	} {
		t.Run(name, func(t *testing.T) {
			hub := oneDeal(priced, history("open", "won", "open"))
			if test.associations != "" {
				hub[associationsPath] = says(207, test.associations)
			}
			hub[contactsPath+"/batch/read"] = says(200, test.contacts)
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				page := readDeals(t, executor, nil)
				if len(page.GetOperations()) != 2 || page.GetOperations()[0].GetEvent().GetIgnore().GetReason() != test.reason {
					t.Fatalf("page = %v", page)
				}
				// That the deal is not won any more is told all the same, about nobody.
				if got := told(t, page); got != "Deal Stage Changed 3 left 3" || tracks(t, page)[0].GetEmail() != "" {
					t.Errorf("told %q", got)
				}
			})
		})
	}
}

// Full histories hold more moves than a page takes, so the read goes on within its deals.
func TestTheMovesOfAPageOfDealsSpanPages(t *testing.T) {
	var stages []string
	for i := range 20 {
		stages = append(stages, []string{"open", "won"}[i%2])
	}
	hub := oneDeal(priced, "[]")
	var rows, links []string
	for id := range 25 {
		rows = append(rows, fmt.Sprintf(`{"id":"%d","properties":%s,"propertiesWithHistory":{"dealstage":%s}}`, id+1, priced, history(stages...)))
		links = append(links, fmt.Sprintf(`{"from":{"id":"%d"},"to":[{"toObjectId":501}]}`, id+1))
	}
	hub[dealsPath] = func(req *http.Request, _ map[string]any) (int, string) {
		if req.URL.Query().Get("after") != "" {
			return 200, `{"results":[]}`
		}
		var ids []string
		for id := range 25 {
			ids = append(ids, fmt.Sprintf(`{"id":"%d"}`, id+1))
		}
		return 200, `{"results":[` + strings.Join(ids, ",") + `],"paging":{"next":{"after":"26"}}}`
	}
	hub[dealsPath+"/batch/read"] = says(200, `{"results":[`+strings.Join(rows, ",")+`]}`)
	hub[associationsPath] = says(200, `{"results":[`+strings.Join(links, ",")+`]}`)
	each(t, hub, func(t *testing.T, executor integrations.Executor) {
		seen := map[string]bool{}
		var checkpoint []byte
		for range 10 {
			page := readDeals(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint = checkpoint })
			for _, event := range tracks(t, page) {
				if seen[event.GetMessageId()] {
					t.Errorf("%s is told twice", event.GetMessageId())
				}
				seen[event.GetMessageId()] = true
			}
			if page.GetComplete() {
				// The oldest of each deal's 20 values says nothing.
				if len(seen) != 25*19 {
					t.Errorf("read %d moves of %d", len(seen), 25*19)
				}
				return
			}
			checkpoint = page.GetCheckpoint()
		}
		t.Fatal("the read does not end")
	})
}

func TestChangedDealsAreSearchedByTheirModification(t *testing.T) {
	hub := oneDeal(priced, history("won"))
	hub[dealsPath] = says(500, `{}`)
	hub[dealsPath+"/search"] = func(_ *http.Request, body map[string]any) (int, string) {
		filter := body["filterGroups"].([]any)[0].(map[string]any)["filters"].([]any)[0].(map[string]any)
		if filter["propertyName"] != "hs_lastmodifieddate" || body["limit"] != float64(25) {
			t.Errorf("search = %v", body)
		}
		return 200, `{"results":[{"id":"7"}]}`
	}
	each(t, hub, func(t *testing.T, executor integrations.Executor) {
		page := readDeals(t, executor, func(req *v1.ReadImportPageRequest) {
			req.Window = &v1.ImportReadWindow{UpdatedFrom: day(1).Format(time.RFC3339), UpdatedUntil: day(2).Format(time.RFC3339)}
		})
		if !page.GetComplete() || len(tracks(t, page)) != 1 {
			t.Errorf("page = %v", page)
		}
	})
}

// A failure that passes makes the read come again, and a refusal stops it: no page is returned in part.
func TestAFailedReadOfDeals(t *testing.T) {
	paths := []string{dealsPath, pipelinesPath, dealsPath + "/batch/read", "/account-info/2026-09/details", associationsPath, contactsPath + "/batch/read"}
	for status, kind := range map[int]v1.IssueKind{
		401: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		403: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		408: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		429: v1.IssueKind_ISSUE_KIND_THROTTLED,
		500: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		504: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		for _, path := range paths {
			hub := oneDeal(`{"amount":"10"}`, history("won"))
			hub[path] = says(status, `{}`)
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				page := readDeals(t, executor, nil)
				if page.GetIssue().GetKind() != kind || page.GetComplete() || len(page.GetOperations()) != 0 {
					t.Errorf("%d of %s: page = %v", status, path, page)
				}
			})
		}
	}
}

// A key without the scope of deals still checks out, with the stream unavailable.
func TestAKeyThatMayNotReadDeals(t *testing.T) {
	for _, refused := range []string{dealsPath, pipelinesPath} {
		hub := account{
			"/account-info/2026-09/details": says(200, `{"portalId":42}`), contactsPath: says(200, `{"results":[]}`),
			dealsPath: says(200, `{"results":[]}`), pipelinesPath: says(200, pipelines),
		}
		hub[refused] = says(403, `{"category":"MISSING_SCOPES"}`)
		each(t, hub, func(t *testing.T, executor integrations.Executor) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Access: integrations.ByCredentials(map[string]string{"serviceKey": "example-key"})},
			})
			streams := report.GetImportStreams()
			if err != nil || len(streams) != 2 || streams[0].GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE ||
				streams[1].GetAvailability() != v1.CheckState_CHECK_STATE_UNAVAILABLE ||
				streams[1].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
				t.Errorf("%s: report = %v, %v", refused, report, err)
			}
		})
	}
}

// The stream is held to the contract of every CRM's won deals. A deal is added in the open stage and moved.
func TestWonDeals(t *testing.T) {
	hubspot.SetMovesPerPage(t, 1)
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(t *testing.T, deal integrationstest.DealHistory) integrationstest.DealReport {
		entries := []string{`{"value":"open","timestamp":"2026-12-01T10:00:00Z"}`}
		for _, move := range slices.Concat(deal.Moves, deal.Later) {
			stage := "later"
			switch {
			case move.Won && move.Elsewhere:
				stage = "900"
			case move.Won:
				stage = "won"
			}
			entries = append(entries, fmt.Sprintf(`{"value":%q,"timestamp":%q}`, stage, move.At.Format(time.RFC3339Nano)))
		}
		slices.Reverse(entries)
		properties, err := json.Marshal(map[string]string{"amount": deal.Amount, "deal_currency_code": deal.Currency})
		if err != nil {
			t.Fatal(err)
		}
		hub := oneDeal(string(properties), "["+strings.Join(entries, ",")+"]")
		hub["/account-info/2026-09/details"] = says(200, `{"companyCurrency":"USD","additionalCurrencies":["EUR"]}`)
		if deal.Nobody {
			hub[associationsPath] = says(207, `{"results":[]}`)
		}
		return integrationstest.DealReport{
			Provider: hubspot.New(&http.Client{Transport: hub}),
			Read: &v1.ReadImportPageRequest{
				Account: &v1.Account{
					ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Id: "42",
					Access: integrations.ByCredentials(map[string]string{"serviceKey": "example-key"}),
				},
				StreamId: "deals", SyncMode: "backfill",
			},
		}
	})
}

// A batch read that could not read some records for now is made again: a deal read without its contact would
// lose its winning for good. A record that is gone is not waited for.
func TestAPartOfABatchThatCouldNotBeRead(t *testing.T) {
	for _, path := range []string{dealsPath + "/batch/read", associationsPath, contactsPath + "/batch/read"} {
		for category, kind := range map[string]v1.IssueKind{
			"INTERNAL_ERROR":   v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
			"OBJECT_NOT_FOUND": v1.IssueKind_ISSUE_KIND_UNSPECIFIED,
		} {
			hub := oneDeal(priced, history("won"))
			whole := hub[path]
			hub[path] = func(req *http.Request, body map[string]any) (int, string) {
				_, answer := whole(req, body)
				return 207, strings.TrimSuffix(answer, "}") + `,"errors":[{"category":"` + category + `"}]}`
			}
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				page := readDeals(t, executor, nil)
				if page.GetIssue().GetKind() != kind || (kind != 0) != (len(page.GetOperations()) == 0) {
					t.Errorf("%s of %s: page = %v", category, path, page)
				}
			})
		}
	}
	hub := oneContact(`{"email":"ada@example.com"}`, `[]`)
	hub[contactsPath+"/batch/read"] = says(207, `{"results":[],"errors":[{"category":"INTERNAL_ERROR"}]}`)
	each(t, hub, func(t *testing.T, executor integrations.Executor) {
		if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
			t.Errorf("contacts: page = %v", page)
		}
	})
}

func TestTheContactWithTheLowestIDOfEveryPageIsChosen(t *testing.T) {
	hub := oneDeal(priced, history("won"))
	hub[associationsPath] = func(_ *http.Request, body map[string]any) (int, string) {
		if body["inputs"].([]any)[0].(map[string]any)["after"] == "next" {
			return 200, `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":501}]}]}`
		}
		return 200, `{"results":[{"from":{"id":"7"},"to":[{"toObjectId":900}],"paging":{"next":{"after":"next"}}}]}`
	}
	each(t, hub, func(t *testing.T, executor integrations.Executor) {
		if got := tracks(t, readDeals(t, executor, nil)); len(got) != 1 || got[0].GetEmail() != "ada@example.com" {
			t.Errorf("tracks = %v", got)
		}
	})
}

func TestDealsAreReadUpToTheBound(t *testing.T) {
	each(t, oneDeal(priced, history("open", "won", "open")), func(t *testing.T, executor integrations.Executor) {
		bounded := func(before string) *v1.ReadImportPageResponse {
			return readDeals(t, executor, func(req *v1.ReadImportPageRequest) {
				req.Window = &v1.ImportReadWindow{OccurredBefore: before}
			})
		}
		if got := told(t, bounded(day(2).Format(time.RFC3339))); got != "Deal Created 1" {
			t.Errorf("told %q", got)
		}
		if page := bounded("yesterday"); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("page = %v", page)
		}
	})
}
