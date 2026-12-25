package acuity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The actions of the appointment webhooks, which the reference of one is the kind of.
const (
	scheduledAction   = "scheduled"
	rescheduledAction = "rescheduled"
	canceledAction    = "canceled"

	eventPrefix = "appointment."
)

var (
	webhookEvents = []string{eventPrefix + scheduledAction, eventPrefix + rescheduledAction, eventPrefix + canceledAction}
	appointmentID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// facts hold when the webhook arrived, the nearest there is to the time of a change Acuity keeps none of.
type facts struct {
	Received time.Time `json:"t"`
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// VerifyCallback reads one signed delivery, whose form names the appointment and what happened to it.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Acuity signs no time.
	if !signature.Verify(req, req.GetSettings()[signingSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	form, err := url.ParseQuery(string(req.GetBody()))
	if req.GetMethod() != http.MethodPost || err != nil || form.Get("action") == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	action := strings.TrimPrefix(form.Get("action"), eventPrefix)
	if !slices.Contains(webhookEvents, eventPrefix+action) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	id := form.Get("id")
	if !appointmentID.MatchString(id) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	received := time.Now().UTC()
	kept, err := json.Marshal(facts{Received: received})
	if err != nil {
		return nil, errResponse
	}
	delivery := "acuity-" + id + "-" + action
	// Two reschedulings of one appointment send the same bytes, and a cancellation may be marked a no-show
	// later, so only their arrival tells the deliveries apart. Acuity retries a delivery that was not
	// accepted, and the event's own id covers one accepted twice.
	if action != scheduledAction {
		delivery += "-" + strconv.FormatInt(received.UnixNano(), 10)
	}
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: action, Id: id, DeliveryId: delivery, Facts: kept}},
		}},
	}, nil
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: items},
	}}
}

func ignored(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

// ResolveNotification reads the appointment a webhook named, as it stands now.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	var said facts
	if !appointmentID.MatchString(ref.GetId()) || json.Unmarshal(ref.GetFacts(), &said) != nil || said.Received.IsZero() ||
		!slices.Contains(webhookEvents, eventPrefix+ref.GetKind()) {
		return nil, errResponse
	}
	c, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	var one appointment
	status, err := a.call(ctx, c, http.MethodGet, "/appointments/"+ref.GetId()+"?excludeForms=true", nil, &one)
	if err != nil {
		return nil, err
	}
	// An appointment of another account, or a deleted one, is refused each time it is asked for.
	if status == http.StatusNotFound || status == http.StatusBadRequest {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	if issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issueOf(status)}, nil
	}
	if strconv.FormatInt(one.ID, 10) != ref.GetId() {
		return nil, errResponse
	}
	if one.Email == "" {
		return ignored("the appointment has no email address"), nil
	}
	start := moment(one.Datetime)
	var id, action string
	at := said.Received
	switch ref.GetKind() {
	case scheduledAction:
		id, action = one.id()+"-booked", booked
		if made := one.made(); !made.IsZero() {
			at = made
		}
	case rescheduledAction:
		if start.IsZero() {
			return nil, errResponse
		}
		// The time and the calendar it was moved to tell one rescheduling from the next.
		id, action = one.id()+"-rescheduled-"+strconv.FormatInt(start.Unix(), 10)+"-"+strconv.FormatInt(one.CalendarID, 10), rescheduled
	case canceledAction:
		id, action = one.id()+"-canceled", cancelled
		// A no-show is a cancellation Acuity marks, and happened when the appointment was to start.
		if one.NoShow {
			id, action = one.id()+"-noshow", missed
			if !start.IsZero() && start.Before(at) {
				at = start
			}
		}
	}
	items, err := one.operations(id, action, at)
	if err != nil {
		return nil, err
	}
	return operations(items...), nil
}

type webhook struct {
	ID     int64
	Event  string
	Target string
	Status string
}

// SetTopicSubscription keeps one active webhook of each appointment event at the address, or removes
// every one. Acuity signs them with the account's API key, which is returned to verify them with.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != appointmentsTopic {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	c, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	var hooks []webhook
	status, err := a.call(ctx, c, http.MethodGet, "/webhooks", nil, &hooks)
	if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issueOf(status)}, err
	}
	var missing []string
	if req.GetActive() {
		missing = slices.Clone(webhookEvents)
	}
	for _, hook := range hooks {
		if hook.Target != req.GetUrl() {
			continue
		}
		if i := slices.Index(missing, hook.Event); i >= 0 && hook.Status == "active" {
			missing = slices.Delete(missing, i, i+1)
			continue
		}
		// A disabled webhook, a second one of an event, or one that is no longer wanted.
		status, err := a.call(ctx, c, http.MethodDelete, "/webhooks/"+strconv.FormatInt(hook.ID, 10), nil, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusNotFound && issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return answered(issueOf(status))
		}
	}
	if !req.GetActive() {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
	}
	response := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{signingSetting: c.key}}
	for _, event := range missing {
		status, err := a.call(ctx, c, http.MethodPost, "/webhooks", map[string]string{"event": event, "target": req.GetUrl()}, nil)
		if err != nil {
			return nil, err
		}
		if response.Issue = issueOf(status); response.Issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			break
		}
	}
	return response, nil
}
