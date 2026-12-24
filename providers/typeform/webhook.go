package typeform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	responseKind = "response"
	// removals is how many webhooks are removed at once.
	removals = 8
	// subscribeTime is how long throttled requests of a subscription are waited for, within the
	// caller's time for the whole call.
	subscribeTime = 12 * time.Second
)

var signature = webhookhmac.Scheme{SignatureHeader: "Typeform-Signature", Prefix: "sha256=", Encoding: webhookhmac.Base64}

// webhookTag names the webhook of an address, so that another address has one of its own.
func webhookTag(address string) string {
	sum := sha256.Sum256([]byte(address))
	return "sphericon-" + hex.EncodeToString(sum[:8])
}

func formIDs(parameter string) []string {
	var ids []string
	for part := range strings.SplitSeq(parameter, ",") {
		if id := strings.TrimSpace(part); formID.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// elsewhere tells whether the responses of the form are kept in another data center, whose webhooks
// this one would never send.
func elsewhere(form listedForm, host string) bool {
	link, err := url.Parse(form.Links.Responses)
	if err != nil || link.Host == host {
		return false
	}
	for _, other := range hosts {
		if link.Host == other {
			return true
		}
	}
	return false
}

// SetTopicSubscription keeps a webhook to the address on each form the Member names, and removes it
// from those an earlier call named and this one does not. An inactive one removes them all.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != responsesTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue)
	}
	secret, named := req.GetVerificationSettings()[secretSetting], formIDs(req.GetParameters()[formsParameter])
	if req.GetActive() && (secret == "" || len(named) == 0) {
		return answer(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
	}
	until := time.Now().Add(subscribeTime)
	hook := func(id string) string { return "/forms/" + id + "/webhooks/" + webhookTag(req.GetUrl()) }
	var remove []string
	for _, earlier := range req.GetPreviousParameters() {
		for _, id := range formIDs(earlier.GetValues()[formsParameter]) {
			if !slices.Contains(named, id) && !slices.Contains(remove, id) {
				remove = append(remove, id)
			}
		}
	}
	if req.GetActive() {
		// Only the list of forms says where each keeps its responses.
		forms, issue, err := a.forms(ctx, acc, until)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		if slices.ContainsFunc(forms, func(form listedForm) bool { return slices.Contains(named, form.ID) && elsewhere(form, acc.host) }) {
			return answer(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
		}
		for _, id := range named {
			_, issue, err := a.patient(ctx, until, acc, http.MethodPut, hook(id), map[string]any{
				"url": req.GetUrl(), "secret": secret, "enabled": true, "verify_ssl": true,
				"event_types": map[string]bool{"form_response": true},
			}, nil)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.TopicSubscriptionResponse{Issue: issue}, err
			}
		}
	} else {
		remove = append(remove, named...)
	}
	var (
		wait    sync.WaitGroup
		mutex   sync.Mutex
		refused v1.CheckIssue
		failed  error
		slots   = make(chan struct{}, removals)
	)
	for _, id := range remove {
		slots <- struct{}{}
		if time.Until(until) <= 0 {
			mutex.Lock()
			refused = v1.CheckIssue_CHECK_ISSUE_THROTTLED
			mutex.Unlock()
			break
		}
		wait.Go(func() {
			defer func() { <-slots }()
			status, issue, err := a.patient(ctx, until, acc, http.MethodDelete, hook(id), nil, nil)
			mutex.Lock()
			defer mutex.Unlock()
			switch {
			case err != nil:
				failed = err
			case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound:
				refused = issue
			}
		})
	}
	wait.Wait()
	if failed != nil {
		return nil, failed
	}
	return answer(refused)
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

// VerifyCallback reads one signed response. A response that answers a question taking a yes or a no
// becomes a reference: whether the form requires that answer is known only from the form itself.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Typeform signs no time, so a repeated delivery is known by its delivery id alone.
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event struct {
		Type     string `json:"event_type"`
		Response struct {
			response
			Definition definition
		} `json:"form_response"`
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Type == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if event.Type != "form_response" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	sent, form := event.Response.response, event.Response.Definition
	if !formID.MatchString(sent.Form) || !responseToken.MatchString(sent.Token) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kept, reason, _ := sent.read(form.Fields)
	delivery := record{Form: sent.Form, Token: sent.Token}.messageID()
	if reason != "" {
		return verified(&v1.BusinessEvents{DeliveryId: delivery, Operations: []*v1.EventSourceResult{
			{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
		}}), nil
	}
	if len(kept.Consents) != 0 {
		ref, err := kept.reference()
		if err != nil {
			return nil, err
		}
		return verified(&v1.BusinessEvents{NotificationReferences: []*v1.NotificationReference{ref}}), nil
	}
	events, err := kept.events(strings.TrimSpace(form.Title), form.Fields, nil)
	if err != nil {
		return nil, err
	}
	return verified(&v1.BusinessEvents{DeliveryId: delivery, Operations: events}), nil
}

// unchanged tells whether the form was last updated before the response landed, so that what it says
// now is what the person was shown. Only the list of forms says when a form was updated.
func (a *Adapter) unchanged(ctx context.Context, acc account, kept record) (bool, v1.CheckIssue, error) {
	forms, issue, err := a.forms(ctx, acc, time.Time{})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return false, issue, err
	}
	i := slices.IndexFunc(forms, func(f listedForm) bool { return f.ID == kept.Form })
	if i < 0 || kept.Landed == 0 {
		return false, issue, nil
	}
	updated, err := time.Parse(time.RFC3339, forms[i].Updated)
	return err == nil && updated.Unix() < kept.Landed, issue, nil
}

// ResolveNotification reads the form a kept response answered, for which of its questions are
// required and what they are called. A form updated since records no consent. The response itself is not read: Typeform gives a new one to the
// Responses API only after a while.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	kept, ok := parseReference(req.GetReference())
	if req.GetReference().GetKind() != responseKind || !ok {
		return nil, errResponse
	}
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	form, status, issue, err := a.form(ctx, acc, kept.Form)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	submission := kept.submission(form)
	if submission != nil {
		// Asked after the form is read, so that an update between the two counts.
		same, issue, err := a.unchanged(ctx, acc, kept)
		if err != nil {
			return nil, err
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ResolveNotificationResponse{Issue: issue}, nil
		}
		if !same {
			submission = nil
		}
	}
	events, err := kept.events(strings.TrimSpace(form.Title), form.Fields, submission)
	if err != nil {
		return nil, err
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: events},
	}}, nil
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}
