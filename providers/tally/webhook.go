package tally

import (
	"context"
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
	"github.com/getsphericon/integrations/webhookhmac"
)

const responseEvent = "FORM_RESPONSE"

var signature = webhookhmac.Scheme{SignatureHeader: "Tally-Signature", Encoding: webhookhmac.Base64}

func formIDs(parameter string) []string {
	var ids []string
	for part := range strings.SplitSeq(parameter, ",") {
		if id := strings.TrimSpace(part); formID.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// webhooks are the calls for the webhooks of the given forms. form narrows the list to one, which is
// also the form a webhook is made on; without it the list is of all the key can reach.
func (a *Adapter) webhooks(key, secret, form string, forms []string) webhooks.Service {
	settings := func() map[string]any {
		return map[string]any{"signingSecret": secret, "eventTypes": []string{responseEvent}}
	}
	return webhooks.Service{
		List: webhooks.Pages(func(ctx context.Context, page int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			var list struct {
				Webhooks []struct {
					ID   string
					Form string `json:"formId"`
					URL  string
				}
				paged
			}
			query := url.Values{"page": {strconv.Itoa(page)}, "limit": {"100"}}
			if form != "" {
				query.Set("formId", form)
			}
			status, issue, err := a.call(ctx, key, http.MethodGet, "/webhooks?"+query.Encode(), nil, &list)
			if form != "" {
				issue = ofForm(status, issue)
			}
			answer := exchange.Answer{Status: status, Issue: issue}
			if err != nil || issue != nil {
				return nil, false, answer, err
			}
			hooks := make([]webhooks.Hook, len(list.Webhooks))
			for i, hook := range list.Webhooks {
				// The secret is not shown, so it is written again.
				hooks[i] = webhooks.Hook{ID: hook.ID, State: webhooks.Outdated}
				if hook.ID != "" && slices.Contains(forms, hook.Form) {
					hooks[i].Address = hook.URL
				}
			}
			return hooks, *list.More, answer, nil
		}),
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			body := settings()
			body["url"], body["formId"] = hook.Address, form
			status, issue, err := a.call(ctx, key, http.MethodPost, "/webhooks", body, nil)
			return hook, exchange.Answer{Status: status, Issue: ofForm(status, issue)}, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			body := settings()
			body["url"], body["isEnabled"] = hook.Address, true
			status, issue, err := a.call(ctx, key, http.MethodPatch, "/webhooks/"+url.PathEscape(hook.ID), body, nil)
			return exchange.Answer{Status: status, Issue: issue}, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			status, issue, err := a.call(ctx, key, http.MethodDelete, "/webhooks/"+url.PathEscape(hook.ID), nil, nil)
			return exchange.Answer{Status: status, Issue: issue}, err
		},
	}
}

// SetTopicSubscription keeps a webhook to the address on each form the Member names, and removes it
// from those an earlier call named and this one does not. An inactive one removes them all.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != responsesTopic {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if key == "" {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	secret, named := req.GetVerificationSettings()[secretSetting], formIDs(req.GetParameters()[formsParameter])
	if req.GetActive() && (secret == "" || len(named) == 0) {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	}
	var dropped []string
	for _, earlier := range req.GetPreviousParameters() {
		for _, id := range formIDs(earlier.GetValues()[formsParameter]) {
			if !slices.Contains(named, id) && !slices.Contains(dropped, id) {
				dropped = append(dropped, id)
			}
		}
	}
	if !req.GetActive() {
		dropped = append(dropped, named...)
	}
	// Removals come first, so that no later failure keeps a form the Member dropped sending.
	var refused *v1.Issue
	if len(dropped) != 0 {
		// One list of all webhooks, so that many forms take no more time to look up than one.
		response, err := webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl()}, a.webhooks(key, secret, "", dropped))
		if err != nil {
			return nil, err
		}
		refused = response.GetIssue()
	}
	if req.GetActive() {
		for _, form := range named {
			response, err := webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: true},
				a.webhooks(key, secret, form, []string{form}))
			if err != nil || response.GetIssue() != nil {
				return response, err
			}
		}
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

type notification struct {
	Type string `json:"eventType"`
	Data struct {
		Response   string `json:"responseId"`
		Submission string `json:"submissionId"`
		Form       string `json:"formId"`
		Name       string `json:"formName"`
		Created    string `json:"createdAt"`
		Fields     []struct {
			Key     string
			Label   string
			Type    string
			Value   json.RawMessage
			Options []struct{ ID, Text string }
		}
	}
}

// VerifyCallback reads one signed response.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Tally signs no time, so a repeated delivery is known by its delivery id alone.
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event notification
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Type == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if event.Type != responseEvent {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	data := event.Data
	sent := response{form: data.Form, title: data.Name, id: data.Submission, submitted: data.Created}
	if sent.id == "" {
		sent.id = data.Response
	}
	if !formID.MatchString(sent.form) || !submissionID.MatchString(sent.id) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	for _, f := range data.Fields {
		options := map[string]string{}
		for _, option := range f.Options {
			options[option.ID] = option.Text
		}
		sent.fields = append(sent.fields, field{id: f.Key, title: f.Label, kind: f.Type, value: f.Value, options: options})
	}
	kept, reason, _ := sent.read()
	if reason != "" {
		return verified(&v1.BusinessEvents{DeliveryId: sent.messageID(), Operations: []*v1.EventSourceResult{
			{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
		}}), nil
	}
	events, err := sent.events(kept)
	if err != nil {
		return nil, err
	}
	return verified(&v1.BusinessEvents{DeliveryId: sent.messageID(), Operations: events}), nil
}
