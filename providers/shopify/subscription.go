package shopify

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/webhooks"
)

const orderSubscriptionTopic = "orders"

type topicCredentials struct {
	*v1.TopicSubscriptionRequest
}

func (c topicCredentials) GetAccount() string     { return c.GetAccountId() }
func (c topicCredentials) GetAccessToken() string { return c.GetOauth().GetAccessToken() }

// includeFields are the order's id and status, and what tells one state of it from another.
var includeFields = []string{"admin_graphql_api_id", "updated_at", "cancelled_at", "financial_status",
	"total_price", "line_items", "refunds"}

const subscriptionQuery = `query OrderSubscriptions($uri: String!, $after: String) {
  webhookSubscriptions(first: 20, after: $after, topics: [ORDERS_PAID, ORDERS_UPDATED], uri: $uri) {
    nodes { id uri topic includeFields }
    pageInfo { hasNextPage endCursor }
  }
}`

const createSubscription = `mutation RegisterOrders($topic: WebhookSubscriptionTopic!, $subscription: WebhookSubscriptionInput!) {
  webhookSubscriptionCreate(topic: $topic, webhookSubscription: $subscription) {
    webhookSubscription { id }
    userErrors { field }
  }
}`

const updateSubscription = `mutation UpdateOrders($id: ID!, $subscription: WebhookSubscriptionInput!) {
  webhookSubscriptionUpdate(id: $id, webhookSubscription: $subscription) {
    webhookSubscription { id }
    userErrors { field }
  }
}`

const deleteSubscription = `mutation ReleaseOrders($id: ID!) {
  webhookSubscriptionDelete(id: $id) {
    deletedWebhookSubscriptionId
    userErrors { field }
  }
}`

type webhookSubscription struct {
	ID, URI, Topic string
	IncludeFields  []string
}

type writtenSubscription struct {
	WebhookSubscription *webhookSubscription
	UserErrors          []userError
}

type userError struct{ Field []string }

type subscriptionData struct {
	WebhookSubscriptions *struct {
		Nodes    []webhookSubscription
		PageInfo pageInfo
	}
	Create *writtenSubscription `json:"webhookSubscriptionCreate"`
	Update *writtenSubscription `json:"webhookSubscriptionUpdate"`
	Delete *struct {
		DeletedWebhookSubscriptionID string
		UserErrors                   []userError
	} `json:"webhookSubscriptionDelete"`
}

// SetTopicSubscription keeps one webhook subscription of each order topic at the address, with the
// fields above, or none.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != orderSubscriptionTopic {
		return &v1.TopicSubscriptionResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	credentials := topicCredentials{req}
	topics := make([]string, len(orderTopics))
	for i, topic := range orderTopics {
		topics[i] = topic.name
	}
	input := map[string]any{"uri": req.GetUrl(), "format": "JSON", "includeFields": includeFields}
	// A mutation says what it refuses in userErrors, beside a successful status.
	// An error of the id is a subscription that is not there.
	refused := func(errors []userError) exchange.Answer {
		answer := exchange.Answer{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}
		if slices.ContainsFunc(errors, func(e userError) bool { return slices.Equal(e.Field, []string{"id"}) }) {
			answer.Status = http.StatusNotFound
		}
		return answer
	}
	write := func(ctx context.Context, query string, variables map[string]any) (string, exchange.Answer, error) {
		response, issue, err := graphql[subscriptionData](ctx, a, credentials, query, variables)
		if err != nil || issue != nil {
			return "", exchange.Answer{Issue: issue}, err
		}
		result := cmp.Or(response.Create, response.Update)
		if result == nil {
			return "", exchange.Answer{}, errResponse
		}
		if len(result.UserErrors) != 0 || result.WebhookSubscription == nil || result.WebhookSubscription.ID == "" {
			return "", refused(result.UserErrors), nil
		}
		return result.WebhookSubscription.ID, exchange.Answer{}, nil
	}
	return webhooks.Reconcile(ctx, webhooks.Subscription{Address: req.GetUrl(), Active: req.GetActive(), Events: topics}, webhooks.Service{
		List: func(ctx context.Context, after string) ([]webhooks.Hook, string, exchange.Answer, error) {
			response, issue, err := graphql[subscriptionData](ctx, a, credentials, subscriptionQuery, map[string]any{"uri": req.GetUrl(), "after": cursorValue(after)})
			if err != nil || issue != nil {
				return nil, "", exchange.Answer{Issue: issue}, err
			}
			page := response.WebhookSubscriptions
			if page == nil {
				return nil, "", exchange.Answer{}, errResponse
			}
			hooks := make([]webhooks.Hook, len(page.Nodes))
			for i, row := range page.Nodes {
				hooks[i].ID = row.ID
				if row.ID == "" || !slices.Contains(topics, row.Topic) {
					continue
				}
				state := webhooks.Outdated
				if slices.Equal(slices.Sorted(slices.Values(row.IncludeFields)), slices.Sorted(slices.Values(includeFields))) {
					state = webhooks.Right
				}
				hooks[i] = webhooks.Hook{ID: row.ID, Address: row.URI, Event: row.Topic, State: state}
			}
			next := ""
			if page.PageInfo.HasNextPage {
				if next = page.PageInfo.EndCursor; next == "" {
					return nil, "", exchange.Answer{}, errResponse
				}
			}
			return hooks, next, exchange.Answer{}, nil
		},
		Create: func(ctx context.Context, hook webhooks.Hook) (webhooks.Hook, exchange.Answer, error) {
			id, answer, err := write(ctx, createSubscription, map[string]any{"topic": hook.Event, "subscription": input})
			hook.ID = id
			return hook, answer, err
		},
		Update: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			_, answer, err := write(ctx, updateSubscription, map[string]any{"id": hook.ID, "subscription": input})
			return answer, err
		},
		Delete: func(ctx context.Context, hook webhooks.Hook) (exchange.Answer, error) {
			response, issue, err := graphql[subscriptionData](ctx, a, credentials, deleteSubscription, map[string]any{"id": hook.ID})
			if err != nil || issue != nil {
				return exchange.Answer{Issue: issue}, err
			}
			if response.Delete == nil {
				return exchange.Answer{}, errResponse
			}
			if len(response.Delete.UserErrors) != 0 || response.Delete.DeletedWebhookSubscriptionID != hook.ID {
				return refused(response.Delete.UserErrors), nil
			}
			return exchange.Answer{}, nil
		},
	})
}
