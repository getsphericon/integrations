package salesforce

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/deals"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	opportunitiesStream = "opportunities"
	// opportunityPage is how many opportunities one page reads the history of.
	opportunityPage = 50
	// maxOperations is what one page of an Import stream may hold.
	maxOperations = 500

	currencyField = "CurrencyIsoCode"
	partnerPath   = "/services/Soap/u/66.0"
)

var opportunities = object{stream: opportunitiesStream, title: "Opportunities", name: "Opportunity"}

type opportunity struct {
	ID              string `json:"Id"`
	SystemModstamp  string
	StageName       string
	IsWon, IsClosed bool
	CurrencyIsoCode string
}

// revision is a record of OpportunityHistory: the opportunity as a change of its stage, amount, probability
// or close date left it. The amount is kept as Salesforce writes it, never as a float.
type revision struct {
	ID            string `json:"Id"`
	OpportunityID string `json:"OpportunityId"`
	StageName     string
	Amount        json.Number
	CreatedDate   string

	at time.Time
}

type stage struct {
	IsWon, IsClosed bool
}

// transition is a change of an opportunity's stage, the first being the stage it was added in.
type transition struct {
	id, action, stage string
	at                time.Time
	amount            string
	won, left         bool
}

type contact struct {
	ID                         string `json:"Id"`
	Email, FirstName, LastName string
}

// person is who an opportunity is about, or why nobody can be told.
type person struct {
	contact
	ignored string
}

// readOpportunities tells what happened to the opportunities of a page, from their own history: the
// record itself says only what it is now.
func (a *Adapter) readOpportunities(ctx context.Context, s session, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	refused := func(issue *v1.Issue, err error) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	var before time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339Nano, bound)
		if err != nil {
			return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
		}
		before = parsed
	}
	currency, multiple, issue, err := a.currency(ctx, s)
	if err != nil || issue != nil {
		return refused(issue, err)
	}
	read := opportunities
	read.columns = []string{"StageName", "IsWon", "IsClosed"}
	if multiple {
		read.columns = append(read.columns, currencyField)
	}
	statement, after, ok := pageQuery(read, opportunityPage, req.GetWindow(), req.GetCheckpoint())
	if !ok {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
	}
	found, issue, err := queryAll[opportunity](ctx, a, s, statement)
	if err != nil || issue != nil {
		return refused(issue, err)
	}
	if len(found) == 0 {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	ids := make([]string, len(found))
	for i, row := range found {
		if !recordID.MatchString(row.ID) {
			return nil, errResponse
		}
		ids[i] = row.ID
	}
	stages, issue, err := a.stages(ctx, s)
	if err != nil || issue != nil {
		return refused(issue, err)
	}
	history, issue, err := a.history(ctx, s, ids)
	if err != nil || issue != nil {
		return refused(issue, err)
	}
	people, issue, err := a.people(ctx, s, ids)
	if err != nil || issue != nil {
		return refused(issue, err)
	}

	out := &v1.ReadImportPageResponse{Complete: len(found) < opportunityPage}
	done := after
	for i, row := range found {
		if multiple {
			currency = row.CurrencyIsoCode
		}
		all := transitions(row, history[row.ID], stages)
		told := 0
		if i == 0 && row.ID == after.Partial {
			told = min(after.Told, len(all))
		}
		for ; told < len(all); told++ {
			if !before.IsZero() && !all[told].at.Before(before) {
				continue
			}
			operations, err := report(row.ID, currency, all[told], people[row.ID])
			if err != nil {
				return nil, err
			}
			if len(out.Operations)+len(operations) > a.pageOperations {
				done.Partial, done.Told, out.Complete = row.ID, told, false
				out.Checkpoint, err = json.Marshal(done)
				return out, err
			}
			out.Operations = append(out.Operations, operations...)
		}
		if done, err = positionAt(req.GetWindow(), row.ID, row.SystemModstamp); err != nil {
			return nil, err
		}
	}
	if !out.Complete {
		out.Checkpoint, err = json.Marshal(done)
	}
	return out, err
}

// transitions reads the stages an opportunity went through. Which of them are won says Salesforce's own
// definition of the stage. Records of one moment count as the last of them: their order within a second is
// not told, and a deal that leaves Won and is won again in it has kept its winning.
func transitions(current opportunity, history []revision, stages map[string]stage) []transition {
	slices.SortFunc(history, func(a, b revision) int { return cmp.Or(a.at.Compare(b.at), strings.Compare(a.ID, b.ID)) })
	var (
		out                 []transition
		name                string
		won, lost, anything bool
	)
	for start, end := 0, 0; start < len(history); start = end {
		for end = start + 1; end < len(history) && history[end].at.Equal(history[start].at); end++ {
		}
		row := history[end-1]
		// Of the latest records of one moment the opportunity itself says which came last.
		if end == len(history) {
			for _, candidate := range history[start:end] {
				if candidate.StageName == current.StageName {
					row = candidate
				}
			}
		}
		if anything && row.StageName == name {
			continue
		}
		known, ok := stages[row.StageName]
		if row.StageName == current.StageName {
			known, ok = stage{IsWon: current.IsWon, IsClosed: current.IsClosed}, true
		}
		isWon, isLost := won, lost
		// A stage the organization no longer has says nothing of the deal.
		if ok {
			isWon, isLost = known.IsWon, known.IsClosed && !known.IsWon
		}
		next := transition{id: row.ID, stage: row.StageName, at: row.at, amount: exact(row.Amount), won: isWon && !won, left: won && !isWon}
		switch {
		case !anything:
			next.action = "Deal Created"
		case next.won:
			next.action = "Deal Won"
		case isLost && !lost:
			next.action = "Deal Lost"
		default:
			next.action = "Deal Stage Changed"
		}
		out = append(out, next)
		name, won, lost, anything = row.StageName, isWon, isLost, true
	}
	return out
}

// exact writes an amount as a plain decimal: Salesforce may write a large one with an exponent.
func exact(amount json.Number) string {
	value, err := decimal.NewFromString(amount.String())
	if err != nil {
		return ""
	}
	return value.String()
}

// report is one transition as the operations of an Import. A deal that left Won is told also when nobody
// can be named; anything else about nobody is ignored with the reason.
func report(dealID, currency string, change transition, who person) ([]*v1.ImportOperation, error) {
	message, at := dealID+":"+change.id, timestamppb.New(change.at)
	event := func(result *v1.EventSourceResult) *v1.ImportOperation {
		result.MessageId, result.OccurredAt = message, at
		return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: result}}
	}
	if who.ignored != "" && !change.left {
		return []*v1.ImportOperation{event(&v1.EventSourceResult{
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: who.ignored}},
		})}, nil
	}
	properties := map[string]any{"dealId": dealID}
	if who.ignored == "" {
		properties["stage"] = change.stage
		if change.amount != "" {
			properties["value"] = json.Number(change.amount)
		}
		if currency != "" {
			properties["currency"] = currency
		}
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	track := &v1.EventSourceTrack{Action: change.action, PropertiesJson: recorded}
	switch {
	case change.won:
		track.Deal = deals.Won(dealID, change.at, change.amount, currency)
	case change.left:
		track.Deal = deals.Left(dealID, change.at)
	}
	tracked := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, Email: who.Email,
		Operation: &v1.EventSourceResult_Track{Track: track},
	}
	if who.ignored != "" {
		return []*v1.ImportOperation{event(tracked)}, nil
	}
	traits := map[string]string{"email": who.Email}
	for name, value := range map[string]string{"firstName": who.FirstName, "lastName": who.LastName} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, err := json.Marshal(traits)
	if err != nil {
		return nil, errResponse
	}
	return []*v1.ImportOperation{
		event(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, Email: who.Email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		}),
		event(tracked),
	}, nil
}

// currency is that of every opportunity of an organization with one currency. One with several names each
// opportunity's own, in a field the others do not have. Without the amount a deal would be told as won
// without its price for good, so a user who may not read it stops the import.
func (a *Adapter) currency(ctx context.Context, s session) (code string, multiple bool, issue *v1.Issue, err error) {
	var description struct {
		Fields []field `exchange:"required"`
	}
	issue, err = a.read(ctx, s, http.MethodGet, "/sobjects/Opportunity/describe", nil, &description)
	if err != nil || issue != nil {
		return "", false, issue, err
	}
	has := func(name string) bool {
		return slices.ContainsFunc(description.Fields, func(f field) bool { return f.Name == name })
	}
	if !has("Amount") || !has("StageName") {
		return "", false, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, nil
	}
	if has(currencyField) {
		return "", true, nil, nil
	}
	code, issue, err = a.organizationCurrency(ctx, s)
	return code, false, issue, err
}

// organizationCurrency asks the SOAP API, the one that names the currency of an organization with one.
func (a *Adapter) organizationCurrency(ctx context.Context, s session) (string, *v1.Issue, error) {
	var token strings.Builder
	if err := xml.EscapeText(&token, []byte(s.token)); err != nil {
		return "", nil, errResponse
	}
	body := `<?xml version="1.0" encoding="utf-8"?>` +
		`<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:urn="urn:partner.soap.sforce.com">` +
		`<soapenv:Header><urn:SessionHeader><urn:sessionId>` + token.String() + `</urn:sessionId></urn:SessionHeader></soapenv:Header>` +
		`<soapenv:Body><urn:getUserInfo/></soapenv:Body></soapenv:Envelope>`
	request := a.service.Request(ctx).SetHeader("Content-Type", "text/xml; charset=UTF-8").SetHeader("Accept", "text/xml").
		SetHeader("SOAPAction", `""`).SetBody(body)
	answer, err := a.service.Do(request, http.MethodPost, "https://"+s.host+partnerPath, nil)
	if err != nil || answer.Issue != nil {
		return "", answer.Issue, err
	}
	var envelope struct {
		Result *struct {
			Multiple bool   `xml:"organizationMultiCurrency"`
			Code     string `xml:"orgDefaultCurrencyIsoCode"`
		} `xml:"Body>getUserInfoResponse>result"`
	}
	if xml.Unmarshal(answer.Body, &envelope) != nil || envelope.Result == nil {
		return "", &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	// Several currencies, though an opportunity shows none of its own: none is guessed.
	if envelope.Result.Multiple {
		return "", nil, nil
	}
	return envelope.Result.Code, nil, nil
}

// stages are those of the organization by name, with whether each closes a deal and wins it.
func (a *Adapter) stages(ctx context.Context, s session) (map[string]stage, *v1.Issue, error) {
	rows, issue, err := queryAll[struct {
		APIName         string `json:"ApiName"`
		IsWon, IsClosed bool
	}](ctx, a, s, "SELECT ApiName, IsWon, IsClosed FROM OpportunityStage")
	if err != nil || issue != nil {
		return nil, issue, err
	}
	stages := make(map[string]stage, len(rows))
	for _, row := range rows {
		stages[row.APIName] = stage{IsWon: row.IsWon, IsClosed: row.IsClosed}
	}
	return stages, nil, nil
}

// history is every record of the stage history of the opportunities.
func (a *Adapter) history(ctx context.Context, s session, ids []string) (map[string][]revision, *v1.Issue, error) {
	rows, issue, err := queryAll[revision](ctx, a, s, "SELECT Id, OpportunityId, StageName, Amount, CreatedDate FROM OpportunityHistory"+
		" WHERE OpportunityId IN "+list(ids)+" ORDER BY OpportunityId, CreatedDate, Id")
	if err != nil || issue != nil {
		return nil, issue, err
	}
	history := make(map[string][]revision, len(ids))
	for _, row := range rows {
		at, err := time.Parse(answeredLayout, row.CreatedDate)
		if err != nil || !recordID.MatchString(row.ID) {
			return nil, nil, errResponse
		}
		row.at = at.UTC()
		history[row.OpportunityID] = append(history[row.OpportunityID], row)
	}
	return history, nil, nil
}

// people are the contacts of the primary contact roles of the opportunities.
func (a *Adapter) people(ctx context.Context, s session, ids []string) (map[string]person, *v1.Issue, error) {
	roles, issue, err := queryAll[struct {
		OpportunityID string `json:"OpportunityId"`
		ContactID     string `json:"ContactId"`
	}](ctx, a, s, "SELECT OpportunityId, ContactId FROM OpportunityContactRole WHERE IsPrimary = true AND OpportunityId IN "+list(ids))
	if err != nil || issue != nil {
		return nil, issue, err
	}
	var contactIDs []string
	for _, role := range roles {
		if recordID.MatchString(role.ContactID) {
			contactIDs = append(contactIDs, role.ContactID)
		}
	}
	contacts := map[string]contact{}
	if len(contactIDs) != 0 {
		rows, issue, err := queryAll[contact](ctx, a, s, "SELECT Id, Email, FirstName, LastName FROM Contact WHERE Id IN "+list(contactIDs))
		if err != nil || issue != nil {
			return nil, issue, err
		}
		for _, row := range rows {
			contacts[row.ID] = row
		}
	}
	people := make(map[string]person, len(ids))
	for _, id := range ids {
		people[id] = person{ignored: "the opportunity has no primary contact role"}
	}
	for _, role := range roles {
		found, readable := contacts[role.ContactID]
		switch {
		case !readable:
			people[role.OpportunityID] = person{ignored: "the opportunity's primary contact cannot be read"}
		case found.Email == "":
			people[role.OpportunityID] = person{ignored: "the opportunity's primary contact has no email address"}
		default:
			people[role.OpportunityID] = person{contact: found}
		}
	}
	return people, nil, nil
}

// list writes ids that match recordID as a list of a query.
func list(ids []string) string {
	return "('" + strings.Join(ids, "', '") + "')"
}

// queryAll reads every batch of a query's answer.
func queryAll[Row any](ctx context.Context, a *Adapter, s session, statement string) ([]Row, *v1.Issue, error) {
	path := "/query?" + url.Values{"q": {statement}}.Encode()
	var rows []Row
	for {
		var page struct {
			Records        []Row `exchange:"required"`
			NextRecordsURL string
		}
		issue, err := a.read(ctx, s, http.MethodGet, path, nil, &page)
		if err != nil || issue != nil {
			return nil, issue, err
		}
		rows = append(rows, page.Records...)
		if page.NextRecordsURL == "" {
			return rows, nil, nil
		}
		next, ok := strings.CutPrefix(page.NextRecordsURL, dataPath)
		if !ok || !strings.HasPrefix(next, "/query/") {
			return nil, nil, errResponse
		}
		path = next
	}
}

// checkOpportunities reads one record of everything a read of opportunities asks for.
func (a *Adapter) checkOpportunities(ctx context.Context, s session) (*v1.Issue, error) {
	for _, statement := range []string{
		"SELECT Id, Amount, StageName, IsWon, IsClosed, SystemModstamp FROM Opportunity LIMIT 1",
		"SELECT Id, OpportunityId, StageName, Amount, CreatedDate FROM OpportunityHistory LIMIT 1",
		"SELECT OpportunityId, ContactId, IsPrimary FROM OpportunityContactRole LIMIT 1",
		"SELECT ApiName, IsWon, IsClosed FROM OpportunityStage LIMIT 1",
		"SELECT Id, Email, FirstName, LastName FROM Contact LIMIT 1",
	} {
		_, issue, err := queryAll[record](ctx, a, s, statement)
		if err != nil || issue != nil {
			return issue, err
		}
	}
	return nil, nil
}
