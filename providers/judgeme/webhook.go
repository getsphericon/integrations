package judgeme

import (
	"context"
	"encoding/json"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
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
	if req.GetTopicId() != reviewsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	s, issue := boundShop(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	subscribed := map[string]string{keySetting: s.token}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive()}, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			var list struct {
				Webhooks []struct {
					Key      string `json:"key"`
					URL      string `json:"url"`
					Failures int    `json:"failure_count"`
				} `json:"webhooks"`
			}
			status, issue, err := a.call(ctx, s, http.MethodGet, "/webhooks", nil, nil, &list)
			found, failing := 0, false
			for _, hook := range list.Webhooks {
				if hook.Key == createdEvent && hook.URL == req.GetUrl() {
					found++
					failing = failing || hook.Failures > 0
				}
			}
			answer := exchange.Answer{Status: status, Issue: issue}
			if found == 0 {
				return nil, "", answer, err
			}
			// A webhook has no id, and a removal takes every one of its event and address: they are one.
			kept := webhooks.Hook{ID: createdEvent, Address: req.GetUrl(), Settings: subscribed}
			// A webhook is kept only if the key it was made with is known to be the present token: Judge.me
			// does not say which token one goes on signing with. One that failed is replaced, since Judge.me
			// does not say when it stops sending to one.
			if found > 1 || failing || req.GetVerificationSettings()[keySetting] != s.token {
				kept.State = webhooks.Unfit
			}
			return []webhooks.Hook{kept}, "", answer, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			status, issue, err := a.call(ctx, s, http.MethodPost, "/webhooks", nil,
				map[string]any{"webhook": map[string]string{"key": createdEvent, "url": hook.Address}}, nil)
			hook.Settings = subscribed
			return hook, exchange.Answer{Status: status, Issue: issue}, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			status, issue, err := a.call(ctx, s, http.MethodDelete, "/webhooks", nil, map[string]string{"key": createdEvent, "url": hook.Address}, nil)
			return exchange.Answer{Status: status, Issue: issue}, err
		},
		// A removal names a webhook by its event and address, so it would take a new one too.
		DeleteFirst: true,
	})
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
	s, issue := boundShop(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if issue != nil {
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
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case issue != nil:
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
