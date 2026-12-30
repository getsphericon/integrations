package amocrm

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"github.com/getsphericon/integrations/internal/deals"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tokenParameter = "token"

	// The kinds of a reference: a deal that was added, and one whose stage changed.
	createdKind = "created"
	statusKind  = "status"

	// The stages every pipeline ends in.
	wonStatus  = 142
	lostStatus = 143

	maxReferences = 100
)

// moveFacts are what a webhook says of a move, or of the stage a deal was added in, kept in the reference: a read
// made later would see the deal as it has become. They hold no personal data.
type moveFacts struct {
	Status   int64 `json:"s"`
	Pipeline int64 `json:"l"`
	At       int64 `json:"t"`
	// From is the stage the deal had before, zero when the webhook does not name it.
	From int64 `json:"f,omitempty"`
}

// left tells whether the move took the deal out of Won. The stage has one id in every pipeline, so a won deal that
// goes to another pipeline can stay won.
func (m moveFacts) left() bool { return m.From == wonStatus && m.Status != wonStatus }

var (
	webhookEvents = []string{"add_lead", "status_lead"}

	// leadKey names the id of a deal in a webhook's form.
	leadKey = regexp.MustCompile(`^leads\[(add|status)\]\[([0-9]{1,4})\]\[id\]$`)
)

type webhook struct {
	Destination string
	Disabled    bool
	Settings    []string
}

// webhookList requires its count in place of the list: the documentation does not say how an empty one is
// answered.
type webhookList struct {
	Total    *int                         `json:"_total_items" exchange:"required"`
	Embedded struct{ Webhooks []webhook } `json:"_embedded"`
}

// SetTopicSubscription keeps one webhook at the address, with a secret token, or removes every webhook
// of the address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != dealsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	acc, _, issue, err := a.bound(ctx, req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	post := func(ctx context.Context, destination string) (exchange.Answer, error) {
		return a.call(ctx, acc, http.MethodPost, "/api/v4/webhooks", nil, map[string]any{"destination": destination, "settings": webhookEvents}, nil)
	}
	remove := func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
		return a.call(ctx, acc, http.MethodDelete, "/api/v4/webhooks", nil, map[string]string{"destination": hook.ID}, nil)
	}
	want := webhooks.Subscription{
		Address: req.GetUrl(), Active: req.GetActive(),
		Token: webhooks.Token{Name: tokenParameter, Secret: req.GetVerificationSettings()[webhookToken]},
	}
	// A webhook has no id: it is named by its destination.
	return webhooks.Reconcile(ctx, want, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			var list webhookList
			answer, err := a.call(ctx, acc, http.MethodGet, "/api/v4/webhooks", nil, nil, &list)
			if list.Total != nil && *list.Total > len(list.Embedded.Webhooks) {
				answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}
			}
			hooks := make([]webhooks.Hook, len(list.Embedded.Webhooks))
			for i, row := range list.Embedded.Webhooks {
				hooks[i] = webhooks.Hook{ID: row.Destination, Address: row.Destination}
				if row.Disabled || slices.ContainsFunc(webhookEvents, func(event string) bool { return !slices.Contains(row.Settings, event) }) {
					hooks[i].State = webhooks.Outdated
				}
			}
			return hooks, "", answer, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := post(ctx, hook.Address)
			return hook, answer, err
		},
		// amoCRM joins what is posted for a destination it has already, so a webhook that was turned off
		// or lacks events starts anew only when it is removed first.
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			answer, err := remove(ctx, hook)
			if err != nil || (answer.Issue != nil && answer.Status != http.StatusNotFound) {
				return answer, err
			}
			return post(ctx, hook.ID)
		},
		Delete: remove,
	})
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback checks the token of the address and names the deals. amoCRM signs nothing, so only
// their ids are trusted, and each deal is read from the account.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secret := req.GetSettings()[webhookToken]
	address, err := url.Parse(req.GetUrl())
	if secret == "" || err != nil || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	form, err := url.ParseQuery(string(req.GetBody()))
	if req.GetMethod() != http.MethodPost || err != nil || len(form) == 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var keys []string
	for key := range form {
		if leadKey.MatchString(key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if len(keys) > maxReferences {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	slices.Sort(keys)
	var references []*v1.NotificationReference
	for _, key := range keys {
		parts := leadKey.FindStringSubmatch(key)
		id, err := strconv.ParseInt(form.Get(key), 10, 64)
		if err != nil || id <= 0 {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		kind, delivery := createdKind, fmt.Sprintf("%d:%s", id, createdKind)
		number := func(name string) int64 {
			value, _ := strconv.ParseInt(form.Get("leads["+parts[1]+"]["+parts[2]+"]["+name+"]"), 10, 64)
			return value
		}
		move := moveFacts{Status: number("status_id"), Pipeline: number("pipeline_id"), At: number("last_modified"), From: number("old_status_id")}
		if parts[1] == statusKind {
			if move.Status <= 0 || move.Pipeline <= 0 || move.At <= 0 {
				return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
			}
			kind, delivery = statusKind, fmt.Sprintf("%d:%s:%d:%d:%d", id, statusKind, move.Pipeline, move.Status, move.At)
		}
		facts, err := json.Marshal(move)
		if err != nil {
			return nil, errResponse
		}
		references = append(references, &v1.NotificationReference{Kind: kind, Id: strconv.FormatInt(id, 10), DeliveryId: delivery, Facts: facts})
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{NotificationReferences: references}}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

type lead struct {
	ID         int64
	Price      json.Number
	StatusID   int64 `json:"status_id"`
	PipelineID int64 `json:"pipeline_id"`
	CreatedAt  int64 `json:"created_at"`
	IsDeleted  bool  `json:"is_deleted"`
	Embedded   struct {
		Contacts []struct {
			ID     int64
			IsMain bool `json:"is_main"`
		}
	} `json:"_embedded"`
}

// contactID is the deal's main contact, or its only one.
func (l lead) contactID() int64 {
	for _, contact := range l.Embedded.Contacts {
		if contact.IsMain {
			return contact.ID
		}
	}
	if len(l.Embedded.Contacts) == 1 {
		return l.Embedded.Contacts[0].ID
	}
	return 0
}

// change is what a move of a deal is recorded as.
func (m moveFacts) change(id int64) (action, message string) {
	switch {
	case m.Status == wonStatus && m.From != wonStatus:
		return "Deal Won", fmt.Sprintf("%d:won:%d", id, m.At)
	case m.Status == lostStatus:
		return "Deal Lost", fmt.Sprintf("%d:lost:%d", id, m.At)
	default:
		return "Deal Stage Changed", fmt.Sprintf("%d:%d:%d:%d", id, m.Pipeline, m.Status, m.At)
	}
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

// read reads one record. The answer is set when there is nothing to go on with.
func (a *Adapter) read(ctx context.Context, acc account, path string, query url.Values, output any) (*v1.ResolveNotificationResponse, error) {
	reply, err := a.call(ctx, acc, http.MethodGet, path, query, nil, output)
	switch {
	case err != nil:
		return nil, err
	// amoCRM answers 204 for a record that does not exist.
	case reply.Status == http.StatusNoContent || reply.Status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	// The account was read just before, so this is the user's rights and not a blocked address.
	case reply.Status == http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case reply.Issue != nil:
		return &v1.ResolveNotificationResponse{Issue: reply.Issue}, nil
	default:
		return nil, nil
	}
}

// ResolveNotification reads the deal, its main contact and the names of its stage and pipeline. The
// person is named by email alone: an id of amoCRM's could be taken for one of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	kind := reference.GetKind()
	id, err := strconv.ParseInt(reference.GetId(), 10, 64)
	var move moveFacts
	if (kind != createdKind && kind != statusKind) || err != nil || id <= 0 || json.Unmarshal(reference.GetFacts(), &move) != nil ||
		kind == statusKind && (move.Status <= 0 || move.At <= 0) {
		return nil, errResponse
	}
	reply, err := a.describe(ctx, req, id, move)
	if err != nil || kind != statusKind || !move.left() {
		return reply, err
	}
	action, message := move.change(id)
	at := time.Unix(move.At, 0).UTC()
	return deals.Leaving{DealID: reference.GetId(), Action: action, MessageID: message, At: at, Left: at}.OrNobody(reply), nil
}

// describe is the change with the deal, its person and the names of its stage and pipeline.
func (a *Adapter) describe(ctx context.Context, req *v1.ResolveNotificationRequest, id int64, move moveFacts) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	kind := reference.GetKind()
	acc, info, issue, err := a.bound(ctx, req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if err != nil || issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	var deal lead
	if stop, err := a.read(ctx, acc, "/api/v4/leads/"+reference.GetId(), url.Values{"with": {"contacts"}}, &deal); stop != nil || err != nil {
		return stop, err
	}
	if deal.ID != id {
		return nil, errResponse
	}
	if deal.IsDeleted {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	// A deal that has moved on is recorded by the event of its later move, but for one that left Won, or that was won and
	// is still won in another pipeline: the later event does not say so.
	stillWon := move.Status == wonStatus && move.From != wonStatus && deal.StatusID == wonStatus
	if kind == statusKind && !move.left() && !stillWon && (deal.StatusID != move.Status || deal.PipelineID != move.Pipeline) {
		return skip("the deal has left that stage"), nil
	}
	person := deal.contactID()
	if person <= 0 {
		return skip("the deal has no main contact"), nil
	}
	var row contact
	if stop, err := a.read(ctx, acc, "/api/v4/contacts/"+strconv.FormatInt(person, 10), nil, &row); stop != nil || err != nil {
		return stop, err
	}
	email := row.email()
	if email == "" {
		return skip("the deal's contact has no email address"), nil
	}
	action, message, at := "Deal Created", fmt.Sprintf("%d:created", deal.ID), deal.CreatedAt
	pipelineID, stageID := deal.PipelineID, deal.StatusID
	if kind == statusKind {
		pipelineID, stageID = move.Pipeline, move.Status
		action, message = move.change(deal.ID)
		at = move.At
	}
	if at <= 0 {
		return nil, errResponse
	}
	properties := map[string]any{"dealId": reference.GetId()}
	if deal.Price != "" {
		properties["value"] = deal.Price
	}
	if info.Currency != "" {
		properties["currency"] = info.Currency
	}
	var pipeline struct {
		Name     string
		Embedded struct {
			Statuses []struct {
				ID   int64
				Name string
			}
		} `json:"_embedded"`
	}
	stop, err := a.read(ctx, acc, "/api/v4/leads/pipelines/"+strconv.FormatInt(pipelineID, 10), nil, &pipeline)
	if err != nil {
		return nil, err
	}
	// A pipeline that is gone or out of sight leaves the deal without its names; a failure waits.
	if stop.GetIssue() != nil {
		return stop, nil
	}
	if pipeline.Name != "" {
		properties["pipeline"] = pipeline.Name
	}
	for _, stage := range pipeline.Embedded.Statuses {
		if stage.ID == stageID && stage.Name != "" {
			properties["stage"] = stage.Name
		}
	}
	traits := map[string]string{"email": email}
	first, last := row.names()
	for name, value := range map[string]string{"firstName": first, "lastName": last} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	moment, track := time.Unix(at, 0).UTC(), &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}
	switch {
	case move.Status == wonStatus && (kind == createdKind || move.From != wonStatus):
		track.Deal = deals.Won(reference.GetId(), moment, deal.Price.String(), info.Currency)
	case kind == statusKind && move.left():
		track.Deal = deals.Left(reference.GetId(), moment)
	}
	occurred := timestamppb.New(moment)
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
