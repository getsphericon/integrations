package kajabi

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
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

type hook struct{ id, event, target string }

// SetTopicSubscription keeps one webhook of each event of the account's site at the address, or
// removes every webhook of the address. The token of the address is the one an earlier answer
// returned, or a new one. It comes beside an issue too, for a webhook may have been written.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue *v1.Issue, err error) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetTopicId() != activityTopic {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
	}
	address, err := url.Parse(req.GetUrl())
	if err != nil {
		return answer(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}, nil)
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil || issue != nil {
		return answer(issue, err)
	}
	site := req.GetAccountId()
	if issue, err := a.bound(ctx, token, site); err != nil || issue != nil {
		return answer(issue, err)
	}
	hooks, issue, err := a.webhooksAt(ctx, token, site, address)
	if err != nil || issue != nil {
		return answer(issue, err)
	}
	response := &v1.TopicSubscriptionResponse{}
	present := make(map[string]bool)
	var target string
	if req.GetActive() {
		secret := req.GetVerificationSettings()[webhookToken]
		if secret == "" {
			secret = rand.Text()
		}
		response.VerificationSettings = map[string]string{webhookToken: secret}
		withToken := *address
		query := withToken.Query()
		query.Set(tokenParameter, secret)
		withToken.RawQuery = query.Encode()
		target = withToken.String()
	}
	for _, found := range hooks {
		if target != "" && found.target == target && slices.Contains(events, found.event) && !present[found.event] {
			present[found.event] = true
			continue
		}
		deleted, err := a.call(a.service.Request(ctx), token, http.MethodDelete, "/v1/hooks/"+found.id, nil)
		if err != nil {
			return nil, err
		}
		if deleted.Status != http.StatusNoContent && deleted.Status != http.StatusNotFound {
			response.Issue = writeIssue(deleted)
			return response, nil
		}
	}
	if !req.GetActive() {
		return response, nil
	}
	for _, event := range events {
		if present[event] {
			continue
		}
		request := a.service.Request(ctx).SetHeader("Content-Type", "application/vnd.api+json").SetBody(map[string]any{"data": map[string]any{
			"type":          "hooks",
			"attributes":    map[string]string{"target_url": target, "event": event},
			"relationships": map[string]any{"site": map[string]any{"data": map[string]string{"type": "sites", "id": site}}},
		}})
		created, err := a.call(request, token, http.MethodPost, "/v1/hooks", nil)
		if err != nil {
			response.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
			return response, nil
		}
		if created.Status != http.StatusCreated {
			response.Issue = writeIssue(created)
			return response, nil
		}
	}
	return response, nil
}

// writeIssue reads a change answered with another status than the documented one.
func writeIssue(answer exchange.Answer) *v1.Issue {
	return cmp.Or(answer.Issue, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
}

// webhooksAt lists the webhooks of the site whose address is the given one, whatever token it has.
func (a *Adapter) webhooksAt(ctx context.Context, token, site string, address *url.URL) ([]hook, *v1.Issue, error) {
	withoutToken := func(target url.URL) string {
		query := target.Query()
		query.Del(tokenParameter)
		target.RawQuery = query.Encode()
		return target.String()
	}
	wanted := withoutToken(*address)
	var found []hook
	for number := 1; number <= maxPages; number++ {
		var page listing
		_, issue, err := a.read(ctx, token, "/v1/hooks", pageQuery(number, 50), &page)
		if err != nil || issue != nil {
			return nil, issue, err
		}
		for _, row := range page.Data {
			var values struct {
				Event  string
				Target string `json:"target_url"`
			}
			if row.attributes(&values) != nil {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
			}
			target, err := url.Parse(values.Target)
			if err != nil || withoutToken(*target) != wanted {
				continue
			}
			if other := row.related("site"); other != "" && other != site {
				continue
			}
			if !recordID.MatchString(row.ID) {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
			}
			found = append(found, hook{id: row.ID, event: values.Event, target: values.Target})
		}
		if page.Links.Next == "" || len(page.Data) == 0 {
			return found, nil, nil
		}
	}
	return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, nil
}
