package pipedrive

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/deals"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const webhookUser = "sphericon"

// The kinds of a reference to a change of a deal, each with the action it is recorded as.
var dealActions = map[string]string{
	"created":  "Deal Created",
	"stage":    "Deal Stage Changed",
	"won":      "Deal Won",
	"lost":     "Deal Lost",
	"reopened": "Deal Reopened",
}

type webhook struct {
	ID       int64
	URL      string          `json:"subscription_url"`
	Object   string          `json:"event_object"`
	Active   json.RawMessage `json:"is_active"`
	User     string          `json:"http_auth_user"`
	Password string          `json:"http_auth_password"`
}

// SetTopicSubscription keeps one webhook at the address, with the present password, or none.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	token, password := req.GetAccount().GetCredentials().GetValues()[tokenSetting], req.GetVerificationSettings()[passwordSetting]
	if req.GetTopicId() != dealsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	if req.GetActive() && password == "" {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			var rows struct {
				Data list[webhook] `json:"data" exchange:"required"`
			}
			answer, err := a.call(ctx, token, http.MethodGet, "/v1/webhooks", nil, &rows)
			hooks := make([]webhooks.Hook, len(rows.Data))
			for i, row := range rows.Data {
				// Pipedrive has no update of a webhook.
				state := webhooks.Unfit
				active := string(row.Active) == "1" || string(row.Active) == "true"
				if active && row.Object == "deal" && row.User == webhookUser && row.Password == password {
					state = webhooks.Right
				}
				hooks[i] = webhooks.Hook{ID: strconv.FormatInt(row.ID, 10), Address: row.URL, State: state}
			}
			return hooks, "", answer, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			answer, err := a.call(ctx, token, http.MethodPost, "/v1/webhooks", map[string]string{
				"name": "Sphericon", "subscription_url": hook.Address, "event_action": "*", "event_object": "deal",
				"http_auth_user": webhookUser, "http_auth_password": password, "version": "2.0",
			}, nil)
			return hook, answer, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, token, http.MethodDelete, "/v1/webhooks/"+hook.ID, nil, nil)
		},
	})
}

// dealFacts are what a webhook says of a deal, kept in the reference: a read made later would see the
// deal as it has become. They hold no personal data. The deal is the reference's id.
type dealFacts struct {
	Deal     int64       `json:"-"`
	Person   int64       `json:"p"`
	Stage    int64       `json:"s,omitempty"`
	Pipeline int64       `json:"l,omitempty"`
	Value    json.Number `json:"v,omitempty"`
	Currency string      `json:"c,omitempty"`
	At       time.Time   `json:"t"`
	// The change won the deal, or took it out of Won.
	Won  bool `json:"w,omitempty"`
	Left bool `json:"x,omitempty"`
}

type dealChange struct {
	Meta struct{ Action, Entity string }
	Data *struct {
		ID         int64
		PersonID   int64 `json:"person_id"`
		StageID    int64 `json:"stage_id"`
		PipelineID int64 `json:"pipeline_id"`
		Value      json.Number
		Currency   string
		Status     string
		AddTime    time.Time `json:"add_time"`
		UpdateTime time.Time `json:"update_time"`
	}
	Previous map[string]json.RawMessage
}

// won and left tell whether the change won the deal or took it out of Won.
func (c dealChange) won() bool {
	_, changed := c.Previous["status"]
	return c.Data.Status == "won" && (changed || c.Meta.Action == "create")
}

func (c dealChange) left() bool {
	return c.Data.Status != "won" && string(c.Previous["status"]) == `"won"`
}

// kind is which change of dealActions the webhook reports, empty for any other edit of the deal.
func (c dealChange) kind() string {
	if c.Meta.Entity != "deal" {
		return ""
	}
	_, statusChanged := c.Previous["status"]
	_, stageChanged := c.Previous["stage_id"]
	switch {
	case c.Meta.Action == "create":
		return "created"
	case c.Meta.Action != "change":
		return ""
	case statusChanged && (c.Data.Status == "won" || c.Data.Status == "lost"):
		return c.Data.Status
	case stageChanged:
		return "stage"
	case c.left():
		return "reopened"
	default:
		return ""
	}
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !authentic(req) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	var change dealChange
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &change) != nil {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	// Any other edit, a deletion, and a deal of a company alone are nothing to act on. A deal that left Won is, whoever
	// it is with.
	if change.Data == nil || change.kind() == "" || (change.Data.PersonID == 0 && !change.left()) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED}, nil
	}
	deal := change.Data
	if deal.UpdateTime.IsZero() {
		deal.UpdateTime = deal.AddTime
	}
	if deal.ID <= 0 || deal.PersonID < 0 || deal.UpdateTime.IsZero() {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}
	facts, err := json.Marshal(dealFacts{
		Person: deal.PersonID, Stage: deal.StageID, Pipeline: deal.PipelineID,
		Value: deal.Value, Currency: deal.Currency, At: deal.UpdateTime.UTC(),
		Won: change.won(), Left: change.left(),
	})
	if err != nil {
		return nil, errResponse
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{
				Kind: change.kind(), Id: strconv.FormatInt(deal.ID, 10), Facts: facts,
				// Pipedrive does not say whether a retry keeps the id of the event, so the deal's own facts identify the delivery.
				DeliveryId: fmt.Sprintf("%d:%s:%d:%s", deal.ID, change.kind(), deal.StageID, deal.UpdateTime.UTC().Format(time.RFC3339Nano)),
			}},
		}},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusNoContent},
	}, nil
}

func authentic(req *v1.VerifyCallbackRequest) bool {
	expected := req.GetSettings()[passwordSetting]
	header := make(http.Header)
	for _, field := range req.GetHeaders() {
		if strings.EqualFold(field.GetName(), "Authorization") {
			for _, value := range field.GetValues() {
				header.Add("Authorization", string(value))
			}
		}
	}
	if expected == "" || len(header.Values("Authorization")) != 1 {
		return false
	}
	user, password, ok := (&http.Request{Header: header}).BasicAuth()
	return ok && subtle.ConstantTimeCompare([]byte(user), []byte(webhookUser))&
		subtle.ConstantTimeCompare([]byte(password), []byte(expected)) == 1
}

// ResolveNotification reads who the deal is with and what its stage is called. The person is named by
// email alone: an id of Pipedrive's could be taken for an id of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	action, known := dealActions[req.GetReference().GetKind()]
	id, err := strconv.ParseInt(req.GetReference().GetId(), 10, 64)
	facts := dealFacts{Deal: id}
	if !known || err != nil || id <= 0 || json.Unmarshal(req.GetReference().GetFacts(), &facts) != nil ||
		facts.Person < 0 || (facts.Person == 0 && !facts.Left) {
		return nil, errResponse
	}
	message := fmt.Sprintf("%d:%s:%s", facts.Deal, req.GetReference().GetKind(), facts.At.Format(time.RFC3339Nano))
	reply, err := a.describe(ctx, req.GetAccount().GetCredentials().GetValues()[tokenSetting], action, message, facts)
	if err != nil || !facts.Left {
		return reply, err
	}
	return deals.Leaving{DealID: req.GetReference().GetId(), Action: action, MessageID: message, At: facts.At, Left: facts.At}.OrNobody(reply), nil
}

// describe is the change of the deal with its person and the names of its stage and pipeline.
func (a *Adapter) describe(ctx context.Context, token, action, message string, facts dealFacts) (*v1.ResolveNotificationResponse, error) {
	if facts.Person == 0 {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	var contact struct{ Data person }
	answer, err := a.call(ctx, token, http.MethodGet, "/api/v2/persons/"+strconv.FormatInt(facts.Person, 10), nil, &contact)
	if err != nil {
		return nil, err
	}
	switch {
	case answer.Status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case answer.Issue != nil:
		return &v1.ResolveNotificationResponse{Issue: answer.Issue}, nil
	}
	email := contact.Data.email()
	if email == "" {
		return operations(&v1.EventSourceResult{
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "the deal's person has no email address"}},
		}), nil
	}
	id := strconv.FormatInt(facts.Deal, 10)
	properties := map[string]any{"dealId": id, "value": facts.Value}
	if facts.Currency != "" {
		properties["currency"] = facts.Currency
	}
	for name, path := range map[string]string{
		"stage": "/api/v2/stages/" + strconv.FormatInt(facts.Stage, 10), "pipeline": "/api/v2/pipelines/" + strconv.FormatInt(facts.Pipeline, 10),
	} {
		title, issue, err := a.name(ctx, token, path)
		if err != nil {
			return nil, err
		}
		if issue != nil {
			return &v1.ResolveNotificationResponse{Issue: issue}, nil
		}
		if title != "" {
			properties[name] = title
		}
	}
	traits := map[string]string{"email": email}
	for name, value := range map[string]string{"firstName": contact.Data.FirstName, "lastName": contact.Data.LastName} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	at, track := timestamppb.New(facts.At), &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}
	switch {
	case facts.Won:
		track.Deal = deals.Won(id, facts.At, facts.Value.String(), facts.Currency)
	case facts.Left:
		track.Deal = deals.Left(id, facts.At)
	}
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: at,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: at,
			Operation: &v1.EventSourceResult_Track{Track: track},
		},
	), nil
}

// name is what a stage or a pipeline is called, empty when it is gone.
func (a *Adapter) name(ctx context.Context, token, path string) (string, *v1.Issue, error) {
	var object struct{ Data struct{ Name string } }
	answer, err := a.call(ctx, token, http.MethodGet, path, nil, &object)
	if err != nil {
		return "", nil, err
	}
	if answer.Status == http.StatusNotFound || answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
		return "", nil, nil
	}
	return object.Data.Name, answer.Issue, nil
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
