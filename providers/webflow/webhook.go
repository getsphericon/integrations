package webflow

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
)

const (
	submissionEvent = "form_submission"
	submissionKind  = "submission"
	tolerance       = 5 * time.Minute
)

type webhook struct {
	ID      string
	URL     string
	Trigger string `json:"triggerType"`
	Secret  string `json:"secretKey"`
}

func (a *Adapter) remove(ctx context.Context, token, id string) (exchange.Answer, error) {
	status, issue, err := a.call(ctx, token, http.MethodDelete, "/webhooks/"+url.PathEscape(id), nil, nil)
	return exchange.Answer{Status: status, Issue: issue}, err
}

// SetTopicSubscription keeps one webhook of the form submissions of the site at the address, or
// removes every one. Webflow gives a webhook's secret only when it is made: a webhook is kept while the
// secret and id an earlier answer returned are passed back, and replaced otherwise.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != submissionsTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token, issue := access(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	secret, saved := req.GetVerificationSettings()[secretSetting], req.GetVerificationSettings()[webhookSetting]
	want := webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive(), Events: []string{submissionEvent}}
	return webhooks.Reconcile(ctx, want, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			var list struct{ Webhooks []webhook }
			status, issue, err := a.site(ctx, token, req.GetAccount().GetId(), http.MethodGet, "/webhooks", nil, &list)
			hooks := lo.FilterMap(list.Webhooks, func(row webhook, _ int) (webhooks.Hook, bool) {
				hook := webhooks.Hook{ID: row.ID, Address: row.URL, Event: row.Trigger, State: webhooks.Unfit}
				if row.ID == saved && secret != "" {
					hook.State, hook.Settings = webhooks.Right, map[string]string{webhookSetting: row.ID, secretSetting: secret}
				}
				return hook, objectID.MatchString(row.ID)
			})
			return hooks, "", exchange.Answer{Status: status, Issue: issue}, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			var made webhook
			status, issue, err := a.site(ctx, token, req.GetAccount().GetId(), http.MethodPost, "/webhooks",
				map[string]string{"triggerType": hook.Event, "url": hook.Address}, &made)
			// Webflow takes no webhook of a site until it is published, which its 409 says.
			answer := exchange.Answer{Status: status, Issue: issue}
			if err != nil || issue != nil {
				return hook, answer, err
			}
			if !objectID.MatchString(made.ID) {
				return hook, answer, errResponse
			}
			// Without a secret of its own nothing it sends can be verified.
			if made.Secret == "" {
				removed, err := a.remove(ctx, token, made.ID)
				if err != nil || (removed.Issue != nil && removed.Status != http.StatusNotFound) {
					return hook, removed, err
				}
				answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
				return hook, answer, nil
			}
			hook.ID, hook.Settings = made.ID, map[string]string{webhookSetting: made.ID, secretSetting: made.Secret}
			return hook, answer, nil
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.remove(ctx, token, hook.ID)
		},
	})
}

func header(req *v1.VerifyCallbackRequest, name string) string {
	var values [][]byte
	for _, h := range req.GetHeaders() {
		if strings.EqualFold(h.GetName(), name) {
			values = append(values, h.GetValues()...)
		}
	}
	if len(values) != 1 {
		return ""
	}
	return string(values[0])
}

// signed reports whether the request carries the hex HMAC-SHA256 of its time, a colon and its body,
// made within the tolerance of now. The time is in milliseconds.
func signed(req *v1.VerifyCallbackRequest, secret string, now time.Time) bool {
	timestamp := header(req, timestampHeader)
	millis, err := strconv.ParseInt(timestamp, 10, 64)
	if secret == "" || err != nil || now.Sub(time.UnixMilli(millis)).Abs() > tolerance {
		return false
	}
	digest, err := hex.DecodeString(header(req, signatureHeader))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + ":"))
	mac.Write(req.GetBody())
	return err == nil && hmac.Equal(digest, mac.Sum(nil))
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply
}

func ignore(reason string) *v1.EventSourceResult {
	return &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}
}

// VerifyCallback reads one signed submission. It becomes a reference: only the form says which field
// asks for the email address.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signed(req, req.GetSettings()[secretSetting], time.Now()) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event struct {
		Trigger string `json:"triggerType"`
		Payload json.RawMessage
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Trigger == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if event.Trigger != submissionEvent {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	var sent struct {
		ID        string
		Site      string `json:"siteId"`
		Form      string `json:"formId"`
		Element   string `json:"formElementId"`
		Submitted string `json:"submittedAt"`
		Data      map[string]json.RawMessage
	}
	if json.Unmarshal(event.Payload, &sent) != nil || !objectID.MatchString(sent.ID) || !objectID.MatchString(sent.Form) ||
		(sent.Element != "" && !objectID.MatchString(sent.Element)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kept, reason, _ := read(sent.ID, sent.Form, sent.Element, sent.Submitted, sent.Data)
	if reason != "" {
		return verified(&v1.BusinessEvents{
			DeliveryId: record{ID: sent.ID}.messageID(), Operations: []*v1.EventSourceResult{ignore(reason)},
		}), nil
	}
	kept.Site = sent.Site
	ref, err := kept.reference()
	if err != nil {
		return nil, err
	}
	return verified(&v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{ref}}), nil
}

// ResolveNotification reads the form a kept submission was sent with, for what each of its fields is.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	kept := record{ID: ref.GetId()}
	if ref.GetKind() != submissionKind || json.Unmarshal(ref.GetFacts(), &kept) != nil || !objectID.MatchString(kept.ID) || kept.Email == "" {
		return nil, errResponse
	}
	token, issue := access(req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	if kept.Site != req.GetAccount().GetId() {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	}
	// A refused list is of the token, not of this submission: it stays to be resolved.
	forms, issue, err := a.forms(ctx, token, req.GetAccount().GetId())
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	i := slices.IndexFunc(forms, func(f form) bool { return f.ID == kept.Form })
	if i < 0 && kept.Element != "" {
		// Publishing the site again can give a form a new id, but not a new element.
		i = slices.IndexFunc(forms, func(f form) bool { return f.Element == kept.Element })
	}
	if i < 0 {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	events := []*v1.EventSourceResult{ignore(noEmailField)}
	if kept.emailField(forms[i]) {
		if events, err = kept.events(forms[i]); err != nil {
			return nil, err
		}
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: events},
	}}, nil
}
