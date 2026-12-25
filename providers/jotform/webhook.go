package jotform

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html"
	"io"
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
func (a *Adapter) webhooks(ctx context.Context, acc account, form string) (map[string]string, int, v1.CheckIssue, error) {
	var content json.RawMessage
	status, issue, err := a.call(ctx, acc, http.MethodGet, "/form/"+form+"/webhooks", nil, &content)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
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

// bare is an address without the token.
func bare(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	query := parsed.Query()
	query.Del(tokenParameter)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// reconcile leaves a form with one webhook to the wanted address among those of the base address, or
// with none when none is wanted. The key was checked before: a form it may not list is gone, deleted or
// another's.
func (a *Adapter) reconcile(ctx context.Context, acc account, form, base, wanted string) (gone bool, _ v1.CheckIssue, _ error) {
	hooks, status, issue, err := a.webhooks(ctx, acc, form)
	if status == http.StatusNotFound || (status == http.StatusUnauthorized && issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS) {
		return true, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, err
	}
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return false, issue, err
	}
	var remove []int
	kept := false
	for id, address := range hooks {
		address = html.UnescapeString(address)
		if bare(address) != bare(base) {
			continue
		}
		if !kept && address == wanted {
			kept = true
			continue
		}
		number, err := strconv.Atoi(id)
		if err != nil {
			return false, 0, errResponse
		}
		remove = append(remove, number)
	}
	// An id is a place in the list, so the last goes first and the others keep theirs.
	slices.Sort(remove)
	for _, id := range slices.Backward(remove) {
		status, issue, err := a.call(ctx, acc, http.MethodDelete, "/form/"+form+"/webhooks/"+strconv.Itoa(id), nil, nil)
		if err != nil || (issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && status != http.StatusNotFound) {
			return false, writeIssue(status, issue), err
		}
	}
	if wanted == "" || kept {
		return false, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	status, issue, err = a.call(ctx, acc, http.MethodPost, "/form/"+form+"/webhooks", url.Values{"webhookURL": {wanted}}, nil)
	return false, writeIssue(status, issue), err
}

// writeIssue reads a refused write that follows a read with the same key: the key is good, and what it
// may not do is change the form.
func writeIssue(status int, issue v1.CheckIssue) v1.CheckIssue {
	if status == http.StatusUnauthorized && issue == v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS {
		return v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED
	}
	return issue
}

// SetTopicSubscription keeps a webhook to the address, with a secret token, on each form the Member
// names, and removes it from those an earlier call named and this one does not. An inactive one removes
// them all.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != submissionsTopic {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue)
	}
	named := formIDs(req.GetParameters()[formsParameter])
	if req.GetActive() && len(named) == 0 {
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
		dropped, named = append(dropped, named...), nil
	}
	owner, issue, err := a.user(ctx, acc)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if owner != req.GetAccountId() {
		return answer(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	// Removals come first, so that no later failure keeps a form the Member dropped sending.
	var refused v1.CheckIssue
	for _, form := range dropped {
		gone, issue, err := a.reconcile(ctx, acc, form, req.GetUrl(), "")
		if err != nil {
			return nil, err
		}
		// A form that is gone sends nothing.
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && !gone {
			refused = issue
		}
	}
	if !req.GetActive() {
		return answer(refused)
	}
	secret := req.GetVerificationSettings()[secretSetting]
	if secret == "" {
		secret = rand.Text()
	}
	wanted, err := url.Parse(req.GetUrl())
	if err != nil {
		return nil, errResponse
	}
	query := wanted.Query()
	query.Set(tokenParameter, secret)
	wanted.RawQuery = query.Encode()
	// The token comes beside an issue too, for a webhook that carries it may have been made.
	response := &v1.TopicSubscriptionResponse{Issue: refused, VerificationSettings: map[string]string{secretSetting: secret}}
	for _, form := range named {
		_, issue, err := a.reconcile(ctx, acc, form, req.GetUrl(), wanted.String())
		if err != nil {
			return nil, err
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			response.Issue = issue
			// A form to set right keeps no other from its webhook.
			if issue != v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED {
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
func (a *Adapter) refused(ctx context.Context, acc account, connected string, status int, issue v1.CheckIssue) (*v1.ResolveNotificationResponse, error) {
	switch {
	case issue == v1.CheckIssue_CHECK_ISSUE_THROTTLED:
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
		if userIssue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED && owner == connected {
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
	acc, issue := accountOf(req.GetCredentials())
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	form, status, issue, err := a.form(ctx, acc, req.GetAccountId(), kept.Form)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return a.refused(ctx, acc, req.GetAccountId(), status, issue)
	}
	var sent submission
	status, issue, err = a.call(ctx, acc, http.MethodGet, "/submission/"+ref.GetId(), nil, &sent)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return a.refused(ctx, acc, req.GetAccountId(), status, issue)
	}
	if sent.Form != kept.Form || sent.Status == deleted {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	sent.ID = ref.GetId()
	questions, _, issue, err := a.questions(ctx, acc, kept.Form)
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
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
