package jotform

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
	"html"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	submissionKind = "submission"
	tokenParameter = "token"
)

// webhooks reads the addresses of a form's webhooks by their ids.
func (a *Adapter) webhooks(ctx context.Context, acc account, form string) (map[string]string, int, *v1.Issue, error) {
	var content json.RawMessage
	status, issue, err := a.call(ctx, acc, http.MethodGet, "/form/"+form+"/webhooks", nil, &content)
	if err != nil || issue != nil {
		return nil, status, issue, err
	}
	hooks := map[string]string{}
	if json.Unmarshal(content, &hooks) == nil {
		return hooks, status, issue, nil
	}
	// An empty or numbered list can come as an array.
	var list []string
	if json.Unmarshal(content, &list) != nil {
		return nil, status, issue, errResponse
	}
	for i, address := range list {
		hooks[strconv.Itoa(i)] = address
	}
	return hooks, status, issue, nil
}

// reconcile leaves a form with one webhook to the address, or with none when the subscription is not
// active. The key was checked before: a form it may not list is gone, deleted or another's.
func (a *Adapter) reconcile(ctx context.Context, acc account, form string, want webhooks.Subscription) (gone bool, _ *v1.Issue, _ error) {
	path := "/form/" + form + "/webhooks"
	response, err := webhooks.Reconcile(ctx, want, webhooks.Service{
		List: func(ctx context.Context, _ string) ([]webhooks.Hook, string, exchange.Answer, error) {
			addresses, status, issue, err := a.webhooks(ctx, acc, form)
			if status == http.StatusNotFound || (status == http.StatusUnauthorized && issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS) {
				gone, issue = true, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
			}
			answer := exchange.Answer{Status: status, Issue: issue}
			if err != nil || issue != nil {
				return nil, "", answer, err
			}
			places := make(map[int]string, len(addresses))
			for id, address := range addresses {
				number, err := strconv.Atoi(id)
				if err != nil {
					return nil, "", answer, errResponse
				}
				places[number] = address
			}
			var hooks []webhooks.Hook
			for _, number := range slices.Sorted(maps.Keys(places)) {
				hooks = append(hooks, webhooks.Hook{ID: strconv.Itoa(number), Address: html.UnescapeString(places[number])})
			}
			return hooks, "", answer, nil
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			status, issue, err := a.call(ctx, acc, http.MethodPost, path, url.Values{"webhookURL": {hook.Address}}, nil)
			return hook, exchange.Answer{Status: status, Issue: issue}, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			status, issue, err := a.call(ctx, acc, http.MethodDelete, path+"/"+hook.ID, nil, nil)
			return exchange.Answer{Status: status, Issue: issue}, err
		},
		// An id is a place in the form's list, so a webhook made before the removals could take the id of
		// one to remove.
		DeleteFirst: true,
	})
	return gone, response.GetIssue(), err
}

// SetTopicSubscription keeps a webhook to the address, with a secret token, on each form the Member
// names, and removes it from those an earlier call named and this one does not. An inactive one removes
// them all.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != submissionsTopic {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	acc, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return answer(issue)
	}
	named := formIDs(req.GetParameters()[formsParameter])
	if req.GetActive() && len(named) == 0 {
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
		dropped, named = append(dropped, named...), nil
	}
	owner, issue, err := a.user(ctx, acc)
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if owner != req.GetAccount().GetId() {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	want := webhooks.Subscription{
		Address: req.GetUrl(),
		Token:   webhooks.Token{Name: tokenParameter, Secret: req.GetVerificationSettings()[secretSetting]},
	}
	// Removals come first, so that no later failure keeps a form the Member dropped sending.
	var refused *v1.Issue
	for _, form := range dropped {
		gone, issue, err := a.reconcile(ctx, acc, form, want)
		if err != nil {
			return nil, err
		}
		// A form that is gone sends nothing.
		if issue != nil && !gone {
			refused = issue
		}
	}
	if !req.GetActive() {
		return answer(refused)
	}
	want.Active = true
	response := &v1.TopicSubscriptionResponse{Issue: refused}
	for _, form := range named {
		_, issue, err := a.reconcile(ctx, acc, form, want)
		if err != nil {
			return nil, err
		}
		if issue != nil {
			response.Issue = issue
			// A form to set right keeps no other from its webhook.
			if issue.GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				return response, nil
			}
		}
	}
	return response, nil
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// fields reads the ids of the form and the submission from a posted form, multipart or not.
func fields(req *v1.VerifyCallbackRequest) (form, id string) {
	var contentType string
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), "Content-Type") && len(header.GetValues()) == 1 {
			contentType = string(header.GetValues()[0])
		}
	}
	kind, parameters, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", ""
	}
	if kind == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(req.GetBody()))
		if err != nil {
			return "", ""
		}
		return values.Get("formID"), values.Get("submissionID")
	}
	if kind != "multipart/form-data" || parameters["boundary"] == "" {
		return "", ""
	}
	reader := multipart.NewReader(bytes.NewReader(req.GetBody()), parameters["boundary"])
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			return form, id
		}
		if err != nil {
			return "", ""
		}
		name := part.FormName()
		if name != "formID" && name != "submissionID" {
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, 64))
		if err != nil {
			return "", ""
		}
		if name == "formID" {
			form = string(value)
		} else {
			id = string(value)
		}
	}
}

// facts are what a reference keeps: the form whose webhook told of the submission.
type facts struct {
	Form string `json:"f"`
}

// VerifyCallback checks the token of the address. Jotform signs nothing, so the body gives only the ids
// of a submission, which is then read from the account.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secret := req.GetSettings()[secretSetting]
	address, err := url.Parse(req.GetUrl())
	if err != nil || secret == "" || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	form, id := fields(req)
	if req.GetMethod() != http.MethodPost || !objectID.MatchString(form) || !objectID.MatchString(id) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kept, err := json.Marshal(facts{Form: form})
	if err != nil {
		return nil, errResponse
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		NotificationReferences: []*v1.NotificationReference{{
			Kind: submissionKind, Id: id, DeliveryId: submission{ID: id}.messageID(), Facts: kept,
		}},
	}}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

// refused answers a read Jotform did not serve.
func (a *Adapter) refused(ctx context.Context, acc account, connected string, status int, issue *v1.Issue) (*v1.ResolveNotificationResponse, error) {
	switch {
	case issue.GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED:
	case status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case status == http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	case status == http.StatusUnauthorized:
		// Jotform refuses another account's form as it refuses a wrong key: the key is asked whose it is.
		owner, userIssue, err := a.user(ctx, acc)
		if err != nil {
			return nil, err
		}
		if userIssue == nil && owner == connected {
			return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
		}
	}
	return &v1.ResolveNotificationResponse{Issue: issue}, nil
}

// ResolveNotification reads the submission the callback named, and its form. One the account does not
// have is ignored.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	var kept facts
	if ref.GetKind() != submissionKind || !objectID.MatchString(ref.GetId()) ||
		json.Unmarshal(ref.GetFacts(), &kept) != nil || !objectID.MatchString(kept.Form) {
		return nil, errResponse
	}
	acc, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	form, status, issue, err := a.form(ctx, acc, req.GetAccount().GetId(), kept.Form)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return a.refused(ctx, acc, req.GetAccount().GetId(), status, issue)
	}
	var sent submission
	status, issue, err = a.call(ctx, acc, http.MethodGet, "/submission/"+ref.GetId(), nil, &sent)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return a.refused(ctx, acc, req.GetAccount().GetId(), status, issue)
	}
	if sent.Form != kept.Form || sent.Status == deleted {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	sent.ID = ref.GetId()
	questions, _, issue, err := a.questions(ctx, acc, kept.Form)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	made, reason, _ := sent.read(questions)
	events := []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}}
	if reason == "" {
		if events, err = sent.events(made, form.Title, acc.reported(questions)); err != nil {
			return nil, err
		}
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: events},
	}}, nil
}
