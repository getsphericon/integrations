package shopify

import (
	"cmp"
	"context"
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const orderSubscriptionTopic = "orders"

type topicCredentials struct {
	*v1.TopicSubscriptionRequest
}

func (c topicCredentials) GetAccount() string     { return c.GetAccountId() }
func (c topicCredentials) GetAccessToken() string { return c.GetOauth().GetAccessToken() }

// includeFields are what a delivery is read from.
var includeFields = []string{"admin_graphql_api_id", "processed_at", "updated_at", "cancelled_at", "currency",
	"total_price", "email", "financial_status", "line_items", "refunds"}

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
	UserErrors          []struct{ Field []string }
}

type subscriptionData struct {
	WebhookSubscriptions *struct {
		Nodes    []webhookSubscription
		PageInfo pageInfo
	}
	Create *writtenSubscription `json:"webhookSubscriptionCreate"`
	Update *writtenSubscription `json:"webhookSubscriptionUpdate"`
	Delete *struct {
		DeletedWebhookSubscriptionID string
		UserErrors                   []struct{ Field []string }
	} `json:"webhookSubscriptionDelete"`
}

// SetTopicSubscription keeps one webhook subscription of each order topic at the address, with the
// fields a delivery is read from, or none.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != orderSubscriptionTopic {
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	credentials := topicCredentials{req}
	present, issue, err := a.orderSubscriptions(ctx, credentials)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetActive() {
		for _, topic := range orderTopics {
			issue, err := a.writeSubscription(ctx, credentials, topic.name, present)
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return &v1.TopicSubscriptionResponse{Issue: issue}, err
			}
		}
		return &v1.TopicSubscriptionResponse{}, nil
	}
	for _, subscription := range present {
		response, issue, err := graphql[subscriptionData](ctx, a, credentials, deleteSubscription, map[string]any{"id": subscription.ID})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		if response.Delete == nil {
			return nil, errResponse
		}
		result := response.Delete
		if len(result.UserErrors) != 0 || result.DeletedWebhookSubscriptionID != subscription.ID {
			return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
		}
	}
	return &v1.TopicSubscriptionResponse{}, nil
}

// writeSubscription creates the topic's subscription, or gives the one present the fields it lacks.
func (a *Adapter) writeSubscription(ctx context.Context, req topicCredentials, topic string, present []webhookSubscription) (v1.CheckIssue, error) {
	input := map[string]any{"uri": req.GetUrl(), "format": "JSON", "includeFields": includeFields}
	query, variables := createSubscription, map[string]any{"topic": topic, "subscription": input}
	if i := slices.IndexFunc(present, func(s webhookSubscription) bool { return s.Topic == topic }); i >= 0 {
		if slices.Equal(slices.Sorted(slices.Values(present[i].IncludeFields)), slices.Sorted(slices.Values(includeFields))) {
			return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		query, variables = updateSubscription, map[string]any{"id": present[i].ID, "subscription": input}
	}
	response, issue, err := graphql[subscriptionData](ctx, a, req, query, variables)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return issue, err
	}
	result := cmp.Or(response.Create, response.Update)
	if result == nil {
		return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	if len(result.UserErrors) != 0 || result.WebhookSubscription == nil || result.WebhookSubscription.ID == "" {
		return v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	}
	return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (a *Adapter) orderSubscriptions(ctx context.Context, req topicCredentials) ([]webhookSubscription, v1.CheckIssue, error) {
	var found []webhookSubscription
	var after string
	for {
		response, issue, err := graphql[subscriptionData](ctx, a, req, subscriptionQuery, map[string]any{"uri": req.GetUrl(), "after": cursorValue(after)})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		page := response.WebhookSubscriptions
		if page == nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		for _, row := range page.Nodes {
			if row.URI == req.GetUrl() && row.ID != "" &&
				slices.ContainsFunc(orderTopics, func(t struct{ header, name string }) bool { return t.name == row.Topic }) {
				found = append(found, row)
			}
		}
		if !page.PageInfo.HasNextPage {
			return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if page.PageInfo.EndCursor == "" || page.PageInfo.EndCursor == after {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		after = page.PageInfo.EndCursor
	}
}
