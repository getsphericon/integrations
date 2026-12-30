package bitrix24

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/deals"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// The kinds of a reference: a deal that was added, and one that was edited or moved.
	createdKind = "created"
	updatedKind = "updated"

	// The event tells nothing of what was edited, so an edit is a change of stage when the event follows
	// the deal's MOVED_TIME within this time. ts is when the event left Bitrix24's queue and MOVED_TIME
	// when the stage last changed, both in whole seconds, and Bitrix24 states no bound on the queue's
	// delay. A longer time would record a move again at every later edit: the app knows a delivery by
	// its reference, not by the message id. A move whose event is queued longer is lost.
	movedWithin = 10 * time.Second

	// The semantics of a stage that wins a deal.
	wonSemantic = "S"

	stageChanged = "Deal Stage Changed"
)

var eventKinds = map[string]string{
	"ONCRMDEALADD": createdKind, "ONCRMDEALUPDATE": updatedKind,
}

// dealFacts keep when the event happened. The deal itself is read from the account.
type dealFacts struct {
	At int64 `json:"t"`
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback checks the application token of an outbound webhook and names the deal. Bitrix24
// signs nothing, so only the deal's id is taken from the body, and the deal is read from the account.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	expected := req.GetSettings()[tokenSetting]
	form, err := url.ParseQuery(string(req.GetBody()))
	if expected == "" || err != nil || subtle.ConstantTimeCompare([]byte(form.Get("auth[application_token]")), []byte(expected)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	if req.GetMethod() != http.MethodPost || form.Get("event") == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind, known := eventKinds[strings.ToUpper(form.Get("event"))]
	if !known {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	id, idErr := strconv.ParseInt(form.Get("data[FIELDS][ID]"), 10, 64)
	at, atErr := strconv.ParseInt(form.Get("ts"), 10, 64)
	if idErr != nil || atErr != nil || id <= 0 || at <= 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kept, err := json.Marshal(dealFacts{At: at})
	if err != nil {
		return nil, errResponse
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		NotificationReferences: []*v1.NotificationReference{{
			Kind: kind, Id: strconv.FormatInt(id, 10), Facts: kept, DeliveryId: fmt.Sprintf("%d:%s:%d", id, kind, at),
		}},
	}}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

type deal struct {
	ID          string
	ContactID   string `json:"CONTACT_ID"`
	StageID     string `json:"STAGE_ID"`
	CategoryID  string `json:"CATEGORY_ID"`
	Semantic    string `json:"STAGE_SEMANTIC_ID"`
	Opportunity string
	Currency    string `json:"CURRENCY_ID"`
	Created     string `json:"DATE_CREATE"`
	Moved       string `json:"MOVED_TIME"`
}

// neverMoved tells whether the deal still has the stage it was added in.
func (d deal) neverMoved() bool {
	created, createdErr := time.Parse(time.RFC3339, d.Created)
	moved, movedErr := time.Parse(time.RFC3339, d.Moved)
	return createdErr == nil && movedErr == nil && !moved.After(created)
}

// addedAt tells whether the deal was added at the time, as nearly as Bitrix24 dates the two.
func (d deal) addedAt(at time.Time) bool {
	created, err := time.Parse(time.RFC3339, d.Created)
	return err == nil && at.Sub(created).Abs() <= time.Second
}

// movedAfter tells whether the deal has changed stage since.
func (d deal) movedAfter(at time.Time) bool {
	moved, err := time.Parse(time.RFC3339, d.Moved)
	return err == nil && moved.After(at)
}

// change is what the event of a deal is recorded as, empty when the deal did not change stage.
func (d deal) change(kind string, at time.Time) (action, message string, occurred time.Time) {
	created, createdErr := time.Parse(time.RFC3339, d.Created)
	if kind == createdKind {
		if createdErr != nil {
			created = at
		}
		return "Deal Created", d.ID + ":created", created
	}
	moved, movedErr := time.Parse(time.RFC3339, d.Moved)
	// An event from before the move is of an earlier edit, and the move has an event of its own.
	since := at.Sub(moved)
	// A deal that never moved keeps the time it was created as the time of its move.
	if createdErr != nil || movedErr != nil || !moved.After(created) || since < 0 || since > movedWithin {
		return "", "", time.Time{}
	}
	switch d.Semantic {
	case wonSemantic:
		action = "Deal Won"
	case "F":
		action = "Deal Lost"
	default:
		action = stageChanged
	}
	// Another edit within movedWithin of the move gives the same id, but is recorded again.
	return action, d.ID + ":" + d.StageID + ":" + moved.UTC().Format(time.RFC3339), moved
}

// stage is a record of a deal's stage history.
type stage struct {
	Semantic string    `json:"STAGE_SEMANTIC_ID"`
	At       time.Time `json:"CREATED_TIME"`
}

// history are the stages the deal has had, the latest first and 50 at most. It is empty when Bitrix24 refuses it for
// good; a failure that passes is an issue, and so is a history that has nothing of the deal yet.
func (a *Adapter) history(ctx context.Context, acc account, id int64) ([]stage, *v1.Issue, error) {
	var found struct{ Items []stage }
	said, err := a.call(ctx, acc, "crm.stagehistory.list", map[string]any{
		"entityTypeId": 2, "order": map[string]string{"ID": "DESC"}, "filter": map[string]any{"OWNER_ID": id},
	}, &found)
	if err != nil || passing(said) {
		return nil, said.Issue, err
	}
	// Every deal has the stage it was added in, so an empty answer is one the history has not caught up with.
	if said.Issue == nil && len(found.Items) == 0 {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
	}
	return found.Items, nil, nil
}

// run is when the deal came to be won, or not to be, as it is by the latest record, and whether an earlier record
// says that it was the opposite before.
func run(history []stage, won bool) (start time.Time, changed bool) {
	for i, record := range history {
		if (record.Semantic == wonSemantic) != won {
			return start, i > 0
		}
		start = record.At
	}
	return start, false
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}

func skip(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

// unread answers a record Bitrix24 did not give.
func unread(said exchange.Answer) *v1.ResolveNotificationResponse {
	var refusal envelope
	// A body of another shape names no error.
	_ = json.Unmarshal(said.Body, &refusal)
	switch {
	case said.Status == http.StatusBadRequest && (refusal.code() == "NOT_FOUND" || strings.Contains(refusal.Description, "Not found")):
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)
	case said.Status == http.StatusBadRequest && said.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED)
	default:
		return &v1.ResolveNotificationResponse{Issue: said.Issue}
	}
}

// ResolveNotification reads the deal, its primary contact and the names of its stage and pipeline.
// The person is named by email alone: an id of Bitrix24's could be taken for one of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	kind := reference.GetKind()
	id, err := strconv.ParseInt(reference.GetId(), 10, 64)
	var facts dealFacts
	if (kind != createdKind && kind != updatedKind) || err != nil || id <= 0 ||
		json.Unmarshal(reference.GetFacts(), &facts) != nil || facts.At <= 0 {
		return nil, errResponse
	}
	acc, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok || acc.host != req.GetAccount().GetId() {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var found deal
	said, err := a.call(ctx, acc, "crm.deal.get", map[string]any{"id": id}, &found)
	if err != nil {
		return nil, err
	}
	if said.Issue != nil {
		return unread(said), nil
	}
	if found.ID != reference.GetId() {
		return nil, errResponse
	}
	happened := time.Unix(facts.At, 0).UTC()
	action, message, at := found.change(kind, happened)
	won := found.Semantic == wonSemantic
	// An event from before the last move of a won deal may be that of its winning.
	if action == "" && (!won || !found.movedAfter(happened)) {
		return skip("the deal's stage did not change"), nil
	}
	track := &v1.EventSourceTrack{Action: action}
	if kind == createdKind && (!won || found.neverMoved()) {
		if won {
			track.Deal = deals.Won(found.ID, at, found.Opportunity, found.Currency)
		}
		return a.describe(ctx, acc, found, track, message, at)
	}
	history, issue, err := a.history(ctx, acc, id)
	if err != nil || issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if len(history) != 0 && (history[0].Semantic == wonSemantic) != won {
		// The deal moved between the two reads, or its last move is not in the history yet.
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}, nil
	}
	start, changed := run(history, won)
	// Added in a won stage and in one ever since: the event of its adding tells of the winning, and no other does.
	added := won && !changed && !start.IsZero() && found.addedAt(start)
	switch {
	case kind == createdKind:
		if added {
			track.Deal = deals.Won(found.ID, at, found.Opportunity, found.Currency)
		}
	case won && len(history) == 0:
		// Without the history a move between pipelines looks like a winning, so the Event says nothing of one.
		if action == "" {
			return skip("the deal's stage did not change"), nil
		}
	case won:
		since := happened.Sub(start)
		switch {
		case action == "" && (added || since < 0 || since > movedWithin):
			return skip("the deal's stage did not change"), nil
		case added || since > movedWithin:
			// It went from the won stage of one pipeline to that of another, which is no second winning.
			track.Action = stageChanged
		default:
			// The winning is named by when it began, wherever the deal has gone since.
			track.Action, message, at = "Deal Won", found.ID+":won:"+start.UTC().Format(time.RFC3339), start
			track.Deal = deals.Won(found.ID, at, found.Opportunity, found.Currency)
		}
	case changed:
		// The deal may have moved on since it left Won, and the event of that move may be lost.
		track.Deal = deals.Left(found.ID, start)
		reply, err := a.describe(ctx, acc, found, track, message, at)
		if err != nil {
			return nil, err
		}
		return deals.Leaving{DealID: found.ID, Action: action, MessageID: message, At: at, Left: start}.OrNobody(reply), nil
	}
	return a.describe(ctx, acc, found, track, message, at)
}

// describe is the Event of track with the deal's primary contact and the names of its stage and pipeline.
func (a *Adapter) describe(ctx context.Context, acc account, found deal, track *v1.EventSourceTrack, message string, at time.Time) (*v1.ResolveNotificationResponse, error) {
	person, err := strconv.ParseInt(found.ContactID, 10, 64)
	if err != nil || person <= 0 {
		return skip("the deal has no contact"), nil
	}
	var row contact
	said, err := a.call(ctx, acc, "crm.contact.get", map[string]any{"id": person}, &row)
	if err != nil {
		return nil, err
	}
	if said.Issue != nil {
		return unread(said), nil
	}
	email := cmp.Or(row.values("EMAIL")...)
	if email == "" {
		return skip("the deal's contact has no email address"), nil
	}
	properties := map[string]any{"dealId": found.ID}
	if value, err := strconv.ParseFloat(found.Opportunity, 64); err == nil && !math.IsInf(value, 0) && !math.IsNaN(value) {
		properties["value"] = value
	}
	if found.Currency != "" {
		properties["currency"] = found.Currency
	}
	stage, pipeline, issue, err := a.names(ctx, acc, found)
	if err != nil || issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if stage != "" {
		properties["stage"] = stage
	}
	if pipeline != "" {
		properties["pipeline"] = pipeline
	}
	traits := map[string]string{"email": email}
	for name, value := range map[string]string{"firstName": row.text("NAME"), "lastName": row.text("LAST_NAME")} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	track.PropertiesJson = recorded
	occurred := timestamppb.New(at)
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: occurred,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: occurred,
			Operation: &v1.EventSourceResult_Track{Track: track},
		},
	), nil
}

// names are what the deal's stage and pipeline are called, each empty when Bitrix24 does not tell.
func (a *Adapter) names(ctx context.Context, acc account, d deal) (stage, pipeline string, _ *v1.Issue, _ error) {
	category, err := strconv.ParseInt(cmp.Or(d.CategoryID, "0"), 10, 64)
	if err != nil || category < 0 {
		return "", "", nil, errResponse
	}
	// The stages of the general pipeline are a directory of their own.
	directory := "DEAL_STAGE"
	if category > 0 {
		directory += "_" + strconv.FormatInt(category, 10)
	}
	var stages []struct{ NAME string }
	said, err := a.call(ctx, acc, "crm.status.list", map[string]any{"filter": map[string]string{"ENTITY_ID": directory, "STATUS_ID": d.StageID}}, &stages)
	if err != nil || passing(said) {
		return "", "", said.Issue, err
	}
	if said.Issue == nil && len(stages) == 1 {
		stage = stages[0].NAME
	}
	var found struct{ Category struct{ Name string } }
	said, err = a.call(ctx, acc, "crm.category.get", map[string]any{"entityTypeId": 2, "id": category}, &found)
	if err != nil || passing(said) {
		return "", "", said.Issue, err
	}
	if said.Issue == nil {
		pipeline = found.Category.Name
	}
	return stage, pipeline, nil, nil
}

// passing is a failure that a later attempt may not meet, so the event waits for it.
func passing(said exchange.Answer) bool {
	switch said.Issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS:
		return true
	}
	return false
}
