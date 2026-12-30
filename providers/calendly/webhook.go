package calendly

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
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

// webhookService is the webhooks of the owner's scope, made with the key.
func (a *Adapter) webhookService(req *v1.TopicSubscriptionRequest, o owner) webhooks.Service {
	token := req.GetAccount().GetCredentials().GetValues()[tokenSetting]
	return webhooks.Service{
		List: func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
			query := o.webhookFilter()
			query.Set("count", "100")
			if cursor != "" {
				query.Set("page_token", cursor)
			}
			var page struct {
				Collection []webhook `exchange:"required"`
				Pagination pagination
			}
			got, err := a.call(ctx, token, http.MethodGet, "/webhook_subscriptions?"+query.Encode(), nil, &page)
			if err != nil || got.Issue != nil {
				return nil, "", got, err
			}
			hooks := make([]webhooks.Hook, len(page.Collection))
			for i, row := range page.Collection {
				state := webhooks.Unfit
				if row.State == "active" && !slices.ContainsFunc(webhookEvents, func(event string) bool { return !slices.Contains(row.Events, event) }) {
					state = webhooks.Right
				}
				hooks[i] = webhooks.Hook{ID: last(row.URI), Address: row.Callback, State: state}
			}
			next, err := page.Pagination.token(cursor)
			return hooks, next, got, err
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			input := map[string]any{
				"url": hook.Address, "events": webhookEvents, "organization": o.organization, "scope": "organization",
				"signing_key": req.GetVerificationSettings()[signingSetting],
			}
			if !o.whole {
				input["scope"], input["user"] = "user", o.user
			}
			got, err := a.call(ctx, token, http.MethodPost, "/webhook_subscriptions", input, nil)
			return hook, got, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(ctx, token, http.MethodDelete, "/webhook_subscriptions/"+hook.ID, nil, nil)
		},
		// Calendly refuses a second webhook of an address with 409, beside a disabled one too.
		DeleteFirst: true,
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
// one. Calendly never shows a webhook's signing key again. The key is the address's own, so a webhook
// at the address was made with it, and an active one with the events is kept.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answered := func(issue *v1.Issue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	if req.GetTopicId() != meetingsTopic {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
	}
	token := req.GetAccount().GetCredentials().GetValues()[tokenSetting]
	if token == "" {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	o, issue, err := a.owner(ctx, token, req.GetAccount().GetId())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	// Another account's token cannot see the webhooks of this one, so it answers no success.
	if o.accountID() != req.GetAccount().GetId() {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	if !req.GetActive() {
		return a.unsubscribe(ctx, req, o)
	}
	if o.refused() {
		return answered(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: true}, a.webhookService(req, o))
}

// unsubscribe removes the webhooks of the address from both scopes, for the role may have changed since
// one was made. A scope the token may not list holds nothing of the account, unless the account's own.
func (a *Adapter) unsubscribe(ctx context.Context, req *v1.TopicSubscriptionRequest, o owner) (*v1.TopicSubscriptionResponse, error) {
	var left *v1.Issue
	for _, whole := range []bool{true, false} {
		scope := o
		scope.whole = whole
		service := a.webhookService(req, scope)
		list, unlisted := service.List, false
		service.List = func(ctx context.Context, cursor string) ([]webhooks.Hook, string, exchange.Answer, error) {
			hooks, next, answer, err := list(ctx, cursor)
			unlisted = answer.Issue.GetKind() == v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
			return hooks, next, answer, err
		}
		response, err := webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl()}, service)
		switch {
		case err != nil:
			return nil, err
		case unlisted:
			if whole == o.whole {
				left = response.GetIssue()
			}
		case response.GetIssue() != nil:
			return response, nil
		}
	}
	return &v1.TopicSubscriptionResponse{Issue: left}, nil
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
