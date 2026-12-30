package hubspot

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/deals"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	dealsPath = "/crm/objects/2026-09/deals"
	// dealsPageSize keeps a page within the 500 operations of the contract: a deal has two for each of the 20
	// stages its history can hold.
	dealsPageSize = 10
	// historyLimit is how many values of a deal's property HubSpot keeps.
	// https://knowledge.hubspot.com/properties/export-property-history
	historyLimit = 20

	stageProperty    = "dealstage"
	amountProperty   = "amount"
	currencyProperty = "deal_currency_code"
)

var dealRecords = records{dealsPath, "hs_lastmodifieddate", dealsPageSize}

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
// A stage that no pipeline has any more says nothing: what it meant cannot be told.
func (r record) changes(stages map[string]stage) []change {
	history := slices.Clone(r.PropertiesWithHistory[stageProperty])
	slices.SortStableFunc(history, func(a, b version) int { return a.Timestamp.Compare(b.Timestamp) })
	// A full history may have lost its beginning: what came before its oldest value is then unknown, so that
	// value is not taken for the adding of the deal or for a winning.
	cut := len(history) >= historyLimit
	var out []change
	var previous stage
	var id string
	known := false
	for i, entry := range history {
		current, ok := stages[entry.Value]
		if !ok || entry.Value == id || entry.Timestamp.IsZero() {
			continue
		}
		next := change{
			action: "Deal Stage Changed", at: entry.Timestamp, stage: current,
			won: current.won && !previous.won, left: !current.won && previous.won,
		}
		switch {
		case i == 0:
			next.action = "Deal Created"
		case next.won:
			next.action = "Deal Won"
		case current.lost && !previous.lost:
			next.action = "Deal Lost"
		}
		if known || !cut {
			out = append(out, next)
		}
		previous, id, known = current, entry.Value, true
	}
	return out
}

// readDeals reads a page of deals and returns every change their stage histories hold. A change is named by
// the deal and its moment, so that reading it again changes nothing.
func (a *Adapter) readDeals(ctx context.Context, key string, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	out := &v1.ReadImportPageResponse{}
	failed := func(issue *v1.Issue, err error) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	ids, issue, err := a.page(ctx, key, dealRecords, req, out)
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	if len(ids) == 0 {
		return out, nil
	}
	stages, issue, err := a.stages(ctx, key)
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	found, issue, err := a.batch(ctx, key, dealsPath, ids, []string{amountProperty, currencyProperty}, []string{stageProperty})
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	currency, issue, err := a.onlyCurrency(ctx, key, found)
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	people, issue, err := a.contactsOf(ctx, key, ids)
	if err != nil || issue != nil {
		return failed(issue, err)
	}
	for _, deal := range found {
		operations, err := deal.operations(deal.changes(stages), people[deal.ID], cmp.Or(deal.text(currencyProperty), currency))
		if err != nil {
			return nil, err
		}
		for _, operation := range operations {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: operation}})
		}
	}
	return out, nil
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
	var associations struct {
		Results []struct {
			From struct{ ID string }
			To   []struct{ ToObjectID json.Number }
		} `exchange:"required"`
	}
	answer, err := a.call(ctx, key, http.MethodPost, "/crm/associations/2026-09/deals/contacts/batch/read", inputs(ids), &associations)
	if err != nil || answer.Issue != nil {
		return nil, answer.Issue, err
	}
	chosen := make(map[string]string)
	var wanted []string
	for _, row := range associations.Results {
		var lowest int64
		for _, to := range row.To {
			if id, err := to.ToObjectID.Int64(); err == nil && id > 0 && (lowest == 0 || id < lowest) {
				lowest = id
			}
		}
		if lowest == 0 {
			continue
		}
		chosen[row.From.ID] = strconv.FormatInt(lowest, 10)
		wanted = append(wanted, chosen[row.From.ID])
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

// operations are the Events of the deal's changes about its contact. Without a contact to name, only that the
// deal is not won any more is still told.
func (r record) operations(changes []change, person record, currency string) ([]*v1.EventSourceResult, error) {
	email := person.text("email")
	var reason string
	switch {
	case person.ID == "":
		reason = "the deal has no contact"
	case email == "":
		reason = "the deal's contact has no email address"
	}
	var claim []byte
	if reason == "" {
		traits := map[string]string{"email": email}
		for name, property := range map[string]string{"firstName": "firstname", "lastName": "lastname"} {
			if value := person.text(property); value != "" {
				traits[name] = value
			}
		}
		var err error
		if claim, err = json.Marshal(traits); err != nil {
			return nil, errResponse
		}
	}
	var out []*v1.EventSourceResult
	ignored := false
	for _, one := range changes {
		if reason != "" && !one.left {
			if !ignored {
				out = append(out, &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
				ignored = true
			}
			continue
		}
		// The amount stays the digits HubSpot gave.
		properties := map[string]any{"dealId": r.ID}
		if amount := json.Number(r.text(amountProperty)); json.Valid([]byte(amount)) {
			properties["value"] = amount
		}
		for name, value := range map[string]string{"currency": currency, "stage": one.stage.name, "pipeline": one.stage.pipeline} {
			if value != "" {
				properties[name] = value
			}
		}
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
		if reason == "" {
			out = append(out, &v1.EventSourceResult{
				Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: at, Email: email,
				Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
			})
		}
		out = append(out, &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: track},
		})
	}
	return out, nil
}
