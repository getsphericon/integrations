package judgeme

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	createdEvent = "review/created"
	reviewKind   = "review"
)

var signature = webhookhmac.Scheme{SignatureHeader: "JUDGEME-HMAC-SHA256"}

// SetTopicSubscription keeps one webhook of new reviews to the address. A review changed or published
// later is the same review, so no other event is asked for. A callback comes without the account, so
// the token Judge.me signs with is returned as its signing key.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != reviewsTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	s, issue := boundShop(req.GetCredentials(), req.GetAccountId())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue)
	}
	var list struct {
		Webhooks []struct {
			Key      string `json:"key"`
			URL      string `json:"url"`
			Failures int    `json:"failure_count"`
		} `json:"webhooks"`
	}
	_, issue, err := a.call(ctx, s, http.MethodGet, "/webhooks", nil, nil, &list)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	found, failing := 0, false
	for _, hook := range list.Webhooks {
		if hook.Key == createdEvent && hook.URL == req.GetUrl() {
			found++
			failing = failing || hook.Failures > 0
		}
	}
	subscribed := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{keySetting: s.token}}
	// A webhook made before the token was replaced is replaced too, as Judge.me does not say which
	// token it goes on signing with.
	earlier := req.GetVerificationSettings()[keySetting]
	if req.GetActive() && found == 1 && !failing && (earlier == "" || earlier == s.token) {
		return subscribed, nil
	}
	// One that failed is replaced, since Judge.me does not say when it stops sending to one.
	if found > 0 {
		status, issue, err := a.call(ctx, s, http.MethodDelete, "/webhooks", nil, map[string]string{"key": createdEvent, "url": req.GetUrl()}, nil)
		if err != nil || (issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound) {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
	}
	if !req.GetActive() {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED)
	}
	hook := map[string]any{"webhook": map[string]string{"key": createdEvent, "url": req.GetUrl()}}
	_, issue, err = a.call(ctx, s, http.MethodPost, "/webhooks", nil, hook, nil)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	return subscribed, nil
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback names the review of a signed webhook. Judge.me does not document what the body
// holds, so the review is read from the API.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Judge.me signs no time, so a repeated delivery is known by its delivery id alone.
	if !signature.Verify(req, req.GetSettings()[keySetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var sent struct {
		Event  string `json:"event"`
		Review struct {
			ID int64 `json:"id"`
		} `json:"review"`
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &sent) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if sent.Event != "" && sent.Event != createdEvent {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if sent.Review.ID <= 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	events := &v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{{
		Kind: reviewKind, Id: strconv.FormatInt(sent.Review.ID, 10), DeliveryId: messageID(sent.Review.ID),
	}}}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

func ignore(reason string) *v1.EventSourceResult {
	return &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}
}

// ResolveNotification reads the review a webhook named.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	id, err := strconv.ParseInt(req.GetReference().GetId(), 10, 64)
	if req.GetReference().GetKind() != reviewKind || err != nil || id <= 0 {
		return nil, errResponse
	}
	s, issue := boundShop(req.GetCredentials(), req.GetAccountId())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	var found struct {
		Review review `json:"review"`
	}
	status, issue, err := a.call(ctx, s, http.MethodGet, "/reviews/"+url.PathEscape(strconv.FormatInt(id, 10)), nil, nil, &found)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	case found.Review.ID != id:
		return nil, errResponse
	}
	events, reason, err := found.Review.events()
	if err != nil {
		return nil, err
	}
	if reason != "" {
		events = []*v1.EventSourceResult{ignore(reason)}
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: events},
	}}, nil
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}
