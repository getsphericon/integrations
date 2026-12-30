package kajabi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"github.com/getsphericon/integrations/internal/webhooks"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
)

// The events the webhooks are created for, and the reference kinds they make.
const (
	purchaseEvent  = "purchase"
	paymentEvent   = "payment_succeeded"
	startedEvent   = "course_started"
	completedEvent = "course_completed"
)

var events = []string{purchaseEvent, paymentEvent, startedEvent, completedEvent}

// VerifyCallback checks the token of the address, as Kajabi signs nothing, and names the record the
// delivery is about. Nothing else of the body is trusted.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outcome := func(outcome v1.CallbackOutcome) (*v1.VerifyCallbackResponse, error) {
		return &v1.VerifyCallbackResponse{Outcome: outcome}, nil
	}
	secret := req.GetSettings()[webhookToken]
	address, err := url.Parse(req.GetUrl())
	if secret == "" || err != nil || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	var delivery struct {
		Event   string
		Payload []struct {
			ID, Type string
			Meta     struct {
				StartedAt   string `json:"started_at"`
				CompletedAt string `json:"completed_at"`
			}
		}
	}
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivery) != nil || delivery.Event == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	if !slices.Contains(events, delivery.Event) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED)
	}
	// id of the record of the given type, empty when the delivery holds none.
	of := func(kind string) string {
		for _, item := range delivery.Payload {
			if item.Type == kind && recordID.MatchString(item.ID) {
				return item.ID
			}
		}
		return ""
	}
	var id string
	switch delivery.Event {
	case purchaseEvent:
		id = of("purchases")
	case paymentEvent:
		id = of("transactions")
	default:
		if course, customer := of("courses"), of("customers"); course != "" && customer != "" {
			id = course + ":" + customer
		}
	}
	if id == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	// Kajabi may send one occurrence twice under two delivery ids, so the record names it. A course
	// event's time is added, so that a later one is read even when an earlier read found nothing.
	deliveryID := delivery.Event + ":" + id
	for _, item := range delivery.Payload {
		value := item.Meta.CompletedAt
		if delivery.Event == startedEvent {
			value = item.Meta.StartedAt
		}
		if at, ok := moment(value); ok && item.Type == "customers" && (delivery.Event == startedEvent || delivery.Event == completedEvent) {
			deliveryID += ":" + strconv.FormatInt(at.Unix(), 10)
			break
		}
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: delivery.Event, Id: id, DeliveryId: deliveryID}},
		}},
	}, nil
}

// SetTopicSubscription keeps one webhook of each event of the account's site at the address, or
// removes every webhook of the address.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != activityTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	token, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues())
	if err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	site := req.GetAccount().GetId()
	if issue, err := a.bound(ctx, token, site); err != nil || issue != nil {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	want := webhooks.Subscription{
		Address: req.GetUrl(), Active: req.GetActive(), Events: events,
		Token: webhooks.Token{Name: tokenParameter, Secret: req.GetVerificationSettings()[webhookToken]},
	}
	return webhooks.Reconcile(ctx, want, webhooks.Service{
		List: webhooks.Pages(func(ctx context.Context, number int) ([]webhooks.Hook, bool, exchange.Answer, error) {
			var page listing
			answer, err := a.call(a.service.Request(ctx).SetQueryParamsFromValues(pageQuery(number, 50)), token, http.MethodGet, "/v1/hooks", &page)
			if err != nil || answer.Issue != nil {
				return nil, false, answer, err
			}
			hooks := make([]webhooks.Hook, len(page.Data))
			for i, row := range page.Data {
				var values struct {
					Event  string
					Target string `json:"target_url"`
				}
				if row.attributes(&values) != nil {
					return nil, false, answer, errResponse
				}
				// A key sees the webhooks of every site of the account.
				hooks[i] = webhooks.Hook{ID: recordID.FindString(row.ID), Event: values.Event}
				if other := row.related("site"); other == "" || other == site {
					hooks[i].Address = values.Target
				}
			}
			return hooks, page.Links.Next != "" && len(page.Data) != 0, answer, nil
		}),
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			request := a.service.Request(ctx).SetHeader("Content-Type", "application/vnd.api+json").SetBody(map[string]any{"data": map[string]any{
				"type":          "hooks",
				"attributes":    map[string]string{"target_url": hook.Address, "event": hook.Event},
				"relationships": map[string]any{"site": map[string]any{"data": map[string]string{"type": "sites", "id": site}}},
			}})
			answer, err := a.call(request, token, http.MethodPost, "/v1/hooks", nil)
			return hook, answer, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			return a.call(a.service.Request(ctx), token, http.MethodDelete, "/v1/hooks/"+hook.ID, nil)
		},
	})
}
