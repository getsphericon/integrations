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
	"google.golang.org/protobuf/types/known/timestamppb"
)

const webhookUser = "sphericon"

// The kinds of a reference to a change of a deal, each with the action it is recorded as.
var dealActions = map[string]string{
	"created": "Deal Created",
	"stage":   "Deal Stage Changed",
	"won":     "Deal Won",
	"lost":    "Deal Lost",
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
	token, password := req.GetCredentials()[tokenSetting], req.GetVerificationSettings()[passwordSetting]
	if req.GetTopicId() != dealsTopic {
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	if req.GetActive() && password == "" {
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
	}
	var hooks struct{ Data []webhook }
	status, err := a.call(ctx, token, http.MethodGet, "/v1/webhooks", nil, &hooks)
	if issue := statusIssue(status); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	var stale []int64
	present := false
	for _, hook := range hooks.Data {
		if hook.URL != req.GetUrl() {
			continue
		}
		active := string(hook.Active) == "1" || string(hook.Active) == "true"
		if req.GetActive() && !present && active && hook.Object == "deal" && hook.User == webhookUser && hook.Password == password {
			present = true
			continue
		}
		stale = append(stale, hook.ID)
	}
	if req.GetActive() && !present {
		status, err := a.call(ctx, token, http.MethodPost, "/v1/webhooks", map[string]string{
			"name": "Sphericon", "subscription_url": req.GetUrl(), "event_action": "*", "event_object": "deal",
			"http_auth_user": webhookUser, "http_auth_password": password, "version": "2.0",
		}, nil)
		if err != nil {
			return nil, err
		}
		if status == http.StatusBadRequest {
			return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
		}
		if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, nil
		}
	}
	// The one it replaces goes last, so that no change of a deal falls between the two.
	for _, id := range stale {
		status, err := a.call(ctx, token, http.MethodDelete, "/v1/webhooks/"+strconv.FormatInt(id, 10), nil, nil)
		if err != nil {
			return nil, err
		}
		if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound {
			return &v1.TopicSubscriptionResponse{Issue: issue}, nil
		}
	}
	return &v1.TopicSubscriptionResponse{}, nil
}

// dealFacts are what a webhook says of a deal, kept in the reference: a read made later would see the
// deal as it has become. They hold no personal data. The deal is the reference's id.
type dealFacts struct {
	Deal     int64     `json:"-"`
	Person   int64     `json:"p"`
	Stage    int64     `json:"s,omitempty"`
	Pipeline int64     `json:"l,omitempty"`
	Value    float64   `json:"v,omitempty"`
	Currency string    `json:"c,omitempty"`
	At       time.Time `json:"t"`
}

type dealChange struct {
	Meta struct{ Action, Entity string }
	Data *struct {
		ID         int64
		PersonID   int64 `json:"person_id"`
		StageID    int64 `json:"stage_id"`
		PipelineID int64 `json:"pipeline_id"`
		Value      float64
		Currency   string
		Status     string
		AddTime    time.Time `json:"add_time"`
		UpdateTime time.Time `json:"update_time"`
	}
	Previous map[string]json.RawMessage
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
	// Any other edit, a deletion, and a deal of a company alone are nothing to act on.
	if change.Data == nil || change.kind() == "" || change.Data.PersonID == 0 {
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
	token := req.GetCredentials()[tokenSetting]
	action, known := dealActions[req.GetReference().GetKind()]
	id, err := strconv.ParseInt(req.GetReference().GetId(), 10, 64)
	facts := dealFacts{Deal: id}
	if !known || err != nil || id <= 0 || json.Unmarshal(req.GetReference().GetFacts(), &facts) != nil || facts.Person <= 0 {
		return nil, errResponse
	}
	var contact struct{ Data person }
	status, err := a.call(ctx, token, http.MethodGet, "/api/v2/persons/"+strconv.FormatInt(facts.Person, 10), nil, &contact)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	default:
		return &v1.ResolveNotificationResponse{Issue: statusIssue(status)}, nil
	}
	email := contact.Data.email()
	if email == "" {
		return operations(&v1.EventSourceResult{
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "the deal's person has no email address"}},
		}), nil
	}
	properties := map[string]any{"dealId": strconv.FormatInt(facts.Deal, 10), "value": facts.Value}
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
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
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
	message, at := fmt.Sprintf("%d:%s:%s", facts.Deal, req.GetReference().GetKind(), facts.At.Format(time.RFC3339Nano)), timestamppb.New(facts.At)
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: at,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: at,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	), nil
}

// name is what a stage or a pipeline is called, empty when it is gone.
func (a *Adapter) name(ctx context.Context, token, path string) (string, v1.CheckIssue, error) {
	var object struct{ Data struct{ Name string } }
	status, err := a.call(ctx, token, http.MethodGet, path, nil, &object)
	if err != nil {
		return "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
	}
	if status == http.StatusNotFound || status == http.StatusForbidden {
		return "", v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	return object.Data.Name, statusIssue(status), nil
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
