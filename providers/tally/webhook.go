package tally

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	responseEvent   = "FORM_RESPONSE"
	maxWebhookPages = 10
)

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

// webhooks are the ids of the webhooks to the address by form, of one form or, without one, of all the
// key can reach. An issue beside some ids says that the list was not read to its end.
func (a *Adapter) webhooks(ctx context.Context, key, form, address string) (map[string][]string, v1.CheckIssue, error) {
	ids := map[string][]string{}
	for page := 1; page <= maxWebhookPages; page++ {
		var list struct {
			Webhooks []struct {
				ID   string
				Form string `json:"formId"`
				URL  string
			}
			More bool `json:"hasMore"`
		}
		query := url.Values{"page": {strconv.Itoa(page)}, "limit": {"100"}}
		if form != "" {
			query.Set("formId", form)
		}
		_, issue, err := a.call(ctx, key, http.MethodGet, "/webhooks?"+query.Encode(), nil, &list)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		for _, hook := range list.Webhooks {
			if hook.URL == address && hook.ID != "" {
				ids[hook.Form] = append(ids[hook.Form], hook.ID)
			}
		}
		if !list.More {
			return ids, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
	return ids, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
}

func (a *Adapter) remove(ctx context.Context, key string, ids []string) (v1.CheckIssue, error) {
	for _, id := range ids {
		status, issue, err := a.call(ctx, key, http.MethodDelete, "/webhooks/"+url.PathEscape(id), nil, nil)
		if err != nil || (issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound) {
			return issue, err
		}
	}
	return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// register keeps one webhook of the form to the address. Tally makes a new one on every create, so an
// earlier one is updated instead.
func (a *Adapter) register(ctx context.Context, key, form, address, secret string) (v1.CheckIssue, error) {
	found, issue, err := a.webhooks(ctx, key, form, address)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return issue, err
	}
	ids := found[form]
	hook := map[string]any{"url": address, "signingSecret": secret, "eventTypes": []string{responseEvent}}
	if len(ids) == 0 {
		hook["formId"] = form
		_, issue, err = a.call(ctx, key, http.MethodPost, "/webhooks", hook, nil)
		return issue, err
	}
	hook["isEnabled"] = true
	_, issue, err = a.call(ctx, key, http.MethodPatch, "/webhooks/"+url.PathEscape(ids[0]), hook, nil)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return issue, err
	}
	return a.remove(ctx, key, ids[1:])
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
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return answer(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	secret, named := req.GetVerificationSettings()[secretSetting], formIDs(req.GetParameters()[formsParameter])
	if req.GetActive() && (secret == "" || len(named) == 0) {
		return answer(v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED)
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
	var refused v1.CheckIssue
	if len(dropped) != 0 {
		// One list of all webhooks, so that many forms take no more time to look up than one.
		found, issue, err := a.webhooks(ctx, key, "", req.GetUrl())
		if err != nil {
			return nil, err
		}
		refused = issue
		for _, form := range dropped {
			issue, err := a.remove(ctx, key, found[form])
			if err != nil {
				return nil, err
			}
			if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				refused = issue
			}
		}
	}
	if req.GetActive() {
		for _, form := range named {
			issue, err := a.register(ctx, key, form, req.GetUrl(), secret)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.TopicSubscriptionResponse{Issue: issue}, err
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
