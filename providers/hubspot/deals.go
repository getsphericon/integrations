package hubspot

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/deals"
	"github.com/samber/lo"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	dealsPath = "/crm/objects/2026-09/deals"
	// historyLimit is how many values of a deal's property HubSpot keeps.
	// https://knowledge.hubspot.com/properties/export-property-history
	historyLimit = 20

	stageProperty    = "dealstage"
	amountProperty   = "amount"
	currencyProperty = "deal_currency_code"
)

var dealRecords = records{dealsPath, "hs_lastmodifieddate"}

// movesPerPage keeps a page within the 500 operations of the contract: a move has two, and the histories of a
// page of deals can hold more moves than one page takes.
var movesPerPage = 200

// dealPosition is where a read of deals goes on: with the listed deals whose moves did not fit, after the last
// one returned of the first of them, and then with the list.
type dealPosition struct {
	IDs   []string  `json:"ids,omitempty"`
	After time.Time `json:"after,omitzero"`
	// List is where the list goes on, unless it has ended.
	List  []byte `json:"list,omitempty"`
	Ended bool   `json:"ended,omitempty"`
}

// stage is a stage of a deal pipeline.
type stage struct {
	name, pipeline string
	won, lost      bool
}

// stages are the stages of every deal pipeline by their ids. HubSpot says what a stage means by the
// probability of closing: 1.0 is Closed Won and 0.0 Closed Lost.
// https://developers.hubspot.com/docs/api-reference/latest/crm/pipelines/guide
func (a *Adapter) stages(ctx context.Context, key string) (map[string]stage, *v1.Issue, error) {
	var pipelines struct {
		Results []struct {
			Label  string
			Stages []struct {
				ID, Label string
				Metadata  struct{ Probability string }
			}
		} `exchange:"required"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "/crm/pipelines/2026-09/deals", nil, &pipelines)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	found := make(map[string]stage)
	for _, pipeline := range pipelines.Results {
		// The deals in its stages would look like deals in removed ones.
		if pipeline.Stages == nil {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
		}
		for _, one := range pipeline.Stages {
			probability, err := strconv.ParseFloat(one.Metadata.Probability, 64)
			found[one.ID] = stage{
				name: one.Label, pipeline: pipeline.Label,
				won: err == nil && probability == 1, lost: err == nil && probability == 0,
			}
		}
	}
	return found, nil, nil
}

// change is a moment a deal came into a stage.
type change struct {
	action string
	at     time.Time
	stage  stage
	// The change won the deal, or took it out of Won.
	won, left bool
}

// changes are what the deal's stage history tells, oldest first. A deal is won from the first of the won stages
// it goes through until it is in another, so a move to the won stage of another pipeline is no second winning.
// A stage that no pipeline has any more says nothing: what it meant cannot be told. The deal may have been won in
// it, so a won stage entered from it is a change of stage and no winning, and any other stage takes the deal out
// of Won, which changes nothing of a deal that was never won.
func (r record) changes(stages map[string]stage) []change {
	history := slices.Clone(r.PropertiesWithHistory[stageProperty])
	// A full history may have lost its beginning: what came before its oldest value is then unknown, so that
	// value is not taken for the adding of the deal or for a winning.
	cut := len(history) >= historyLimit
	slices.SortStableFunc(history, func(a, b version) int { return a.Timestamp.Compare(b.Timestamp) })
	// A moment names a change, so it has one.
	history = slices.CompactFunc(history, func(a, b version) bool { return a.Timestamp.Equal(b.Timestamp) })
	var out []change
	var previous stage
	var id string
	known, removed := false, false
	for i, entry := range history {
		current, ok := stages[entry.Value]
		if !ok {
			removed = true
			continue
		}
		fromRemoved := removed
		removed = false
		if (entry.Value == id && !fromRemoved) || entry.Timestamp.IsZero() {
			continue
		}
		next := change{
			action: "Deal Stage Changed", at: entry.Timestamp, stage: current,
			won: current.won && !previous.won && !fromRemoved, left: !current.won && (previous.won || fromRemoved),
		}
		switch {
		case i == 0:
			next.action = "Deal Created"
		case next.won:
			next.action = "Deal Won"
		case current.lost && !previous.lost:
			next.action = "Deal Lost"
		}
		if known || !cut || fromRemoved {
			out = append(out, next)
		}
		previous, id, known = current, entry.Value, true
	}
	return out
}

// readDeals reads a page of deals and returns the changes their stage histories hold, on several pages when they
// are many. A change is named by the deal and its moment, so that reading it again changes nothing.
func (a *Adapter) readDeals(ctx context.Context, key string, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	failed := func(issue *v1.Issue, err error) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	var position dealPosition
	if len(req.GetCheckpoint()) != 0 && json.Unmarshal(req.GetCheckpoint(), &position) != nil {
		return failed(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
	}
	// A read of history takes what occurred before the bound alone.
	var before time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339Nano, bound)
		if err != nil {
			return failed(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
		}
		before = parsed
	}
	if len(position.IDs) == 0 {
		listed := &v1.ReadImportPageResponse{}
		ids, issue, err := a.page(ctx, key, dealRecords, req.GetWindow(), position.List, listed)
		if err != nil || issue != nil {
			return failed(issue, err)
		}
		position = dealPosition{IDs: ids, List: listed.GetCheckpoint(), Ended: listed.GetComplete()}
	}
	out := &v1.ReadImportPageResponse{}
	if len(position.IDs) != 0 {
		rest, issue, err := a.moves(ctx, key, position, before, out)
		if err != nil || issue != nil {
			return failed(issue, err)
		}
		position.IDs, position.After = rest.IDs, rest.After
	}
	if len(position.IDs) == 0 && position.Ended {
		out.Complete = true
		return out, nil
	}
	checkpoint, err := json.Marshal(position)
	if err != nil {
		return nil, errResponse
	}
	out.Checkpoint = checkpoint
	return out, nil
}

// moves puts into out the changes of the position's deals, as many as a page takes, and says which are left.
func (a *Adapter) moves(ctx context.Context, key string, position dealPosition, before time.Time, out *v1.ReadImportPageResponse) (dealPosition, *v1.Issue, error) {
	var rest dealPosition
	stages, issue, err := a.stages(ctx, key)
	if err != nil || issue != nil {
		return rest, issue, err
	}
	found, issue, err := a.batch(ctx, key, dealsPath, position.IDs, []string{amountProperty, currencyProperty, stageProperty}, []string{stageProperty})
	if err != nil || issue != nil {
		return rest, issue, err
	}
	// A deal in a stage came into it at some moment, so without a history its answer is not whole.
	if slices.ContainsFunc(found, func(deal record) bool {
		return deal.text(stageProperty) != "" && len(deal.PropertiesWithHistory[stageProperty]) == 0
	}) {
		return rest, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	currency, issue, err := a.onlyCurrency(ctx, key, found)
	if err != nil || issue != nil {
		return rest, issue, err
	}
	people, issue, err := a.contactsOf(ctx, key, position.IDs)
	if err != nil || issue != nil {
		return rest, issue, err
	}
	room := movesPerPage
	for i, id := range position.IDs {
		// A deal deleted since it was listed is not returned.
		at := slices.IndexFunc(found, func(one record) bool { return one.ID == id })
		if at < 0 {
			continue
		}
		var after time.Time
		if i == 0 {
			after = position.After
		}
		if room == 0 {
			return dealPosition{IDs: position.IDs[i:], After: after}, nil, nil
		}
		deal, person := found[at], people[id]
		changes, reason := deal.changes(stages), person.unnamed()
		if !before.IsZero() {
			changes = slices.DeleteFunc(changes, func(one change) bool { return !one.at.Before(before) })
		}
		if reason != "" {
			// Without a contact to name, only that the deal is not won any more is still told.
			all := len(changes)
			changes = slices.DeleteFunc(changes, func(one change) bool { return !one.left })
			if after.IsZero() && len(changes) < all {
				out.Operations = append(out.Operations, event(&v1.EventSourceResult{
					Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}},
				}))
			}
		}
		changes = slices.DeleteFunc(changes, func(one change) bool { return !one.at.After(after) })
		taken := min(room, len(changes))
		for _, one := range changes[:taken] {
			results, err := deal.results(one, person, cmp.Or(deal.text(currencyProperty), currency))
			if err != nil {
				return rest, nil, err
			}
			for _, result := range results {
				out.Operations = append(out.Operations, event(result))
			}
		}
		room -= taken
		if taken < len(changes) {
			return dealPosition{IDs: position.IDs[i:], After: changes[taken-1].at}, nil, nil
		}
	}
	return rest, nil, nil
}

func event(result *v1.EventSourceResult) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: result}}
}

// onlyCurrency is the currency of an account that has no other, in which every deal's amount then is, asked for
// when a deal names none. It is empty for an account with several.
// https://developers.hubspot.com/docs/api-reference/latest/account/account-information/guide
func (a *Adapter) onlyCurrency(ctx context.Context, key string, found []record) (string, *v1.Issue, error) {
	if !slices.ContainsFunc(found, func(deal record) bool { return deal.text(currencyProperty) == "" }) {
		return "", nil, nil
	}
	var account struct {
		CompanyCurrency      string
		AdditionalCurrencies []string `exchange:"required"`
	}
	answer, err := a.call(ctx, key, http.MethodGet, "/account-info/2026-09/details", nil, &account)
	if err != nil || answer.Issue != nil || len(account.AdditionalCurrencies) != 0 {
		return "", answer.Issue, err
	}
	return account.CompanyCurrency, nil, nil
}

// contactsOf are the contacts the deals are about, by the deals' ids. HubSpot names no primary contact of a deal,
// so of several it is the one with the lowest id, the same at every read.
func (a *Adapter) contactsOf(ctx context.Context, key string, ids []string) (map[string]record, *v1.Issue, error) {
	lowest, issue, err := a.lowestContacts(ctx, key, ids)
	if err != nil || issue != nil {
		return nil, issue, err
	}
	chosen := make(map[string]string, len(lowest))
	var wanted []string
	for deal, id := range lowest {
		chosen[deal] = strconv.FormatInt(id, 10)
		wanted = append(wanted, chosen[deal])
	}
	if len(wanted) == 0 {
		return nil, nil, nil
	}
	slices.Sort(wanted)
	contacts, issue, err := a.batch(ctx, key, contactsPath, slices.Compact(wanted), []string{"email", "firstname", "lastname"}, nil)
	if err != nil || issue != nil {
		return nil, issue, err
	}
	people := make(map[string]record, len(chosen))
	for deal, id := range chosen {
		if i := slices.IndexFunc(contacts, func(one record) bool { return one.ID == id }); i >= 0 {
			people[deal] = contacts[i]
		}
	}
	return people, nil, nil
}

// lowestContacts is the lowest id of each deal's associated contacts, read through every page of them.
// https://developers.hubspot.com/docs/api-reference/latest/crm/associations/associate-records/batch/get-associations
func (a *Adapter) lowestContacts(ctx context.Context, key string, ids []string) (map[string]int64, *v1.Issue, error) {
	lowest := make(map[string]int64)
	for request := inputs(ids); len(request.Inputs) != 0; {
		var page struct {
			Results []struct {
				From   struct{ ID string }
				To     []struct{ ToObjectID json.Number }
				Paging paging
			} `exchange:"required"`
			Errors []batchError
		}
		answer, err := a.call(ctx, key, http.MethodPost, "/crm/associations/2026-09/deals/contacts/batch/read", request, &page)
		if err != nil || answer.Issue != nil {
			return nil, answer.Issue, err
		}
		if issue := unread(page.Errors); issue != nil {
			return nil, issue, nil
		}
		var more []input
		for _, row := range page.Results {
			// HubSpot always gives the list: without it the deal would look like one with no contact.
			if row.To == nil {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
			}
			for _, to := range row.To {
				id, err := to.ToObjectID.Int64()
				if found := lowest[row.From.ID]; err == nil && id > 0 && (found == 0 || id < found) {
					lowest[row.From.ID] = id
				}
			}
			after := row.Paging.Next.After
			if after == "" {
				continue
			}
			if slices.Contains(request.Inputs, input{ID: row.From.ID, After: after}) {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
			}
			more = append(more, input{ID: row.From.ID, After: after})
		}
		request.Inputs = more
	}
	return lowest, nil, nil
}

// unnamed is why a deal's Events cannot be about this contact, empty when they can.
func (r record) unnamed() string {
	switch {
	case r.ID == "":
		return "the deal has no contact"
	case r.text("email") == "":
		return "the deal's contact has no email address"
	}
	return ""
}

// results are the Track of one change of the deal, after the Identify of its contact when there is one to name.
func (r record) results(one change, person record, currency string) ([]*v1.EventSourceResult, error) {
	// The amount stays the digits HubSpot gave.
	properties := map[string]any{"dealId": r.ID}
	if amount := json.Number(r.text(amountProperty)); json.Valid([]byte(amount)) {
		properties["value"] = amount
	}
	maps.Copy(properties, lo.OmitByValues(map[string]any{
		"currency": currency, "stage": one.stage.name, "pipeline": one.stage.pipeline,
	}, []any{""}))
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	track := &v1.EventSourceTrack{Action: one.action, PropertiesJson: recorded}
	switch {
	case one.won:
		track.Deal = deals.Won(r.ID, one.at, r.text(amountProperty), currency)
	case one.left:
		track.Deal = deals.Left(r.ID, one.at)
	}
	message, at := r.ID+":"+one.at.UTC().Format(time.RFC3339Nano), timestamppb.New(one.at)
	result := &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: at,
		Operation: &v1.EventSourceResult_Track{Track: track},
	}
	if person.unnamed() != "" {
		return []*v1.EventSourceResult{result}, nil
	}
	result.Email = person.text("email")
	traits := lo.OmitByValues(map[string]string{
		"email": result.Email, "firstName": person.text("firstname"), "lastName": person.text("lastname"),
	}, []string{""})
	claim, err := json.Marshal(traits)
	if err != nil {
		return nil, errResponse
	}
	return []*v1.EventSourceResult{{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: at, Email: result.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}, result}, nil
}
