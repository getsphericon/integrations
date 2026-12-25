package calendly

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	created = "invitee.created"
	// canceled is sent for the old booking of a rescheduling too.
	canceled = "invitee.canceled"
	noShow   = "invitee_no_show.created"
)

var (
	webhookEvents = []string{created, canceled, noShow}
	signature     = webhookhmac.Combined{
		SignatureHeader: "Calendly-Webhook-Signature", PairSeparator: ",", TimestampKey: "t", SignatureKey: "v1",
		Delimiter: ".", Tolerance: 5 * time.Minute,
	}
)

type webhook struct {
	URI      string
	Callback string `json:"callback_url"`
	State    string
	Events   []string
}

func (o owner) webhookFilter() url.Values {
	query := url.Values{"organization": {o.organization}, "scope": {"organization"}}
	if !o.whole {
		query.Set("scope", "user")
		query.Set("user", o.user)
	}
	return query
}

// webhooksAt lists the webhooks of the owner that call the address.
func (a *Adapter) webhooksAt(ctx context.Context, token string, o owner, address string) ([]webhook, v1.CheckIssue, error) {
	query := o.webhookFilter()
	query.Set("count", "100")
	var found []webhook
	for {
		var page struct {
			Collection []webhook
			Pagination pagination
		}
		got, err := a.call(ctx, token, http.MethodGet, "/webhook_subscriptions?"+query.Encode(), nil, &page)
		if err != nil || got.issue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, got.issue(), err
		}
		for _, hook := range page.Collection {
			if hook.Callback != address {
				continue
			}
			if last(hook.URI) == "" {
				return nil, 0, errResponse
			}
			found = append(found, hook)
		}
		next, err := page.Pagination.token(query.Get("page_token"))
		if err != nil || next == "" {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
		query.Set("page_token", next)
	}
}

// pagination names the next page by its whole address, of which only the token is taken: the access
// token goes to no address an answer names.
type pagination struct {
	Next string `json:"next_page"`
}

func (p pagination) token(current string) (string, error) {
	if p.Next == "" {
		return "", nil
	}
	next, err := url.Parse(p.Next)
	if err != nil {
		return "", errResponse
	}
	token := next.Query().Get("page_token")
	if token == "" || token == current || len(token) > 1024 {
		return "", errResponse
	}
	return token, nil
}

// SetTopicSubscription keeps one active webhook of the meeting events at the address, or removes every
// one. Calendly never shows a webhook's signing key again, so a webhook is kept only when the key it
// was made with came back with the request, and is otherwise replaced.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != meetingsTopic {
		return answered(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	token := req.GetCredentials()[tokenSetting]
	if token == "" {
		return answered(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	o, issue, err := a.owner(ctx, token, req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	// Another account's token cannot see the webhooks of this one, so it answers no success.
	if o.accountID() != req.GetAccountId() {
		return answered(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	if !req.GetActive() {
		issue, err := a.unsubscribe(ctx, token, o, req.GetUrl())
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if o.refused() {
		return answered(v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED)
	}
	hooks, issue, err := a.webhooksAt(ctx, token, o, req.GetUrl())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	key := req.GetVerificationSettings()[signingSetting]
	kept := -1
	if key != "" {
		kept = slices.IndexFunc(hooks, func(hook webhook) bool {
			return hook.State == "active" &&
				!slices.ContainsFunc(webhookEvents, func(event string) bool { return !slices.Contains(hook.Events, event) })
		})
	}
	// Calendly takes one webhook for an address, so the old one goes before the new one is made.
	for i, hook := range hooks {
		if i == kept {
			continue
		}
		if issue, err := a.remove(ctx, token, hook); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
	}
	// A key handed back is used again, so that a lost answer never leaves a webhook signed with a key
	// the caller does not hold.
	if key == "" {
		key = rand.Text()
	}
	response := &v1.TopicSubscriptionResponse{VerificationSettings: map[string]string{signingSetting: key}}
	if kept >= 0 {
		return response, nil
	}
	input := map[string]any{
		"url": req.GetUrl(), "events": webhookEvents, "organization": o.organization, "scope": "organization", "signing_key": key,
	}
	if !o.whole {
		input["scope"], input["user"] = "user", o.user
	}
	got, err := a.call(ctx, token, http.MethodPost, "/webhook_subscriptions", input, nil)
	if err != nil {
		return nil, err
	}
	response.Issue = got.issue()
	return response, nil
}

// unsubscribe removes the webhooks of the address from both scopes, for the role may have changed since
// one was made. A scope the token may not list holds nothing of the account, unless the account's own.
func (a *Adapter) unsubscribe(ctx context.Context, token string, o owner, address string) (v1.CheckIssue, error) {
	var left v1.CheckIssue
	for _, whole := range []bool{true, false} {
		scope := o
		scope.whole = whole
		hooks, issue, err := a.webhooksAt(ctx, token, scope, address)
		if err != nil {
			return 0, err
		}
		if issue == v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED {
			if whole == o.whole {
				left = issue
			}
			continue
		}
		if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, nil
		}
		for _, hook := range hooks {
			if issue, err := a.remove(ctx, token, hook); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return issue, err
			}
		}
	}
	return left, nil
}

// remove deletes a webhook, which may be gone already.
func (a *Adapter) remove(ctx context.Context, token string, hook webhook) (v1.CheckIssue, error) {
	got, err := a.call(ctx, token, http.MethodDelete, "/webhook_subscriptions/"+last(hook.URI), nil, nil)
	if err != nil || got.status == http.StatusNotFound {
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
	}
	return got.issue(), nil
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// VerifyCallback reads one signed delivery, which holds the whole invitee and their meeting. Each
// invitee of a group meeting is delivered by itself.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[signingSetting], a.now()) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivery struct {
		Event   string
		Payload json.RawMessage
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivery) != nil || delivery.Event == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if !slices.Contains(webhookEvents, delivery.Event) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	var sent struct {
		invitee
		Meeting meeting `json:"scheduled_event"`
	}
	if json.Unmarshal(delivery.Payload, &sent) != nil || last(sent.URI) == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var what occurrence
	var ok bool
	switch delivery.Event {
	case created:
		what, ok = sent.booking()
	case canceled:
		if sent.Rescheduled {
			return ignored("the meeting was rescheduled, which the new booking reports"), nil
		}
		what, ok = sent.cancellation()
	case noShow:
		what, ok = sent.missed()
	}
	if !ok {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	if sent.Email == "" {
		return ignored("the invitee has no email address"), nil
	}
	identify, track, err := what.operations(sent.invitee, sent.Meeting)
	if err != nil {
		return nil, err
	}
	return verified(&v1.BusinessEvents{DeliveryId: track.GetMessageId(), Operations: []*v1.EventSourceResult{identify, track}}), nil
}

func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply
}

func ignored(reason string) *v1.VerifyCallbackResponse {
	return verified(&v1.BusinessEvents{Operations: []*v1.EventSourceResult{
		{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
	}})
}
