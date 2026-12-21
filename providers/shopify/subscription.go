package shopify

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const orderSubscriptionTopic = "orders"

type topicCredentials struct {
	*v1.TopicSubscriptionRequest
}

func (c topicCredentials) GetAccount() string     { return c.GetAccountId() }
func (c topicCredentials) GetAccessToken() string { return c.GetOauth().GetAccessToken() }

const subscriptionQuery = `query OrderSubscriptions($uri: String!, $after: String) {
  webhookSubscriptions(first: 20, after: $after, topics: [ORDERS_PAID], uri: $uri) {
    nodes { id uri topic }
    pageInfo { hasNextPage endCursor }
  }
}`

const createSubscription = `mutation RegisterOrders($uri: String!) {
  webhookSubscriptionCreate(topic: ORDERS_PAID, webhookSubscription: {
    uri: $uri, format: JSON,
    includeFields: ["admin_graphql_api_id", "processed_at", "currency", "total_price",
      "email", "financial_status", "line_items"]
  }) {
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
}

type subscriptionData struct {
	WebhookSubscriptions *struct {
		Nodes    []webhookSubscription
		PageInfo pageInfo
	}
	Create *struct {
		WebhookSubscription *webhookSubscription
		UserErrors          []struct{ Field []string }
	} `json:"webhookSubscriptionCreate"`
	Delete *struct {
		DeletedWebhookSubscriptionID string
		UserErrors                   []struct{ Field []string }
	} `json:"webhookSubscriptionDelete"`
}

func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	if req.GetTopicId() != orderSubscriptionTopic {
		return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	credentials := topicCredentials{req}
	ids, issue, err := a.orderSubscriptions(ctx, credentials)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	if req.GetActive() {
		if len(ids) != 0 {
			return &v1.TopicSubscriptionResponse{}, nil
		}
		response, issue, err := graphql[subscriptionData](ctx, a, credentials, createSubscription, map[string]any{"uri": req.GetUrl()})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		if response.Create == nil {
			return nil, errResponse
		}
		result := response.Create
		if len(result.UserErrors) != 0 || result.WebhookSubscription == nil || result.WebhookSubscription.ID == "" {
			return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
		}
		return &v1.TopicSubscriptionResponse{}, nil
	}
	for _, id := range ids {
		response, issue, err := graphql[subscriptionData](ctx, a, credentials, deleteSubscription, map[string]any{"id": id})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.TopicSubscriptionResponse{Issue: issue}, err
		}
		if response.Delete == nil {
			return nil, errResponse
		}
		result := response.Delete
		if len(result.UserErrors) != 0 || result.DeletedWebhookSubscriptionID != id {
			return &v1.TopicSubscriptionResponse{Issue: v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED}, nil
		}
	}
	return &v1.TopicSubscriptionResponse{}, nil
}

func (a *Adapter) orderSubscriptions(ctx context.Context, req topicCredentials) ([]string, v1.CheckIssue, error) {
	var ids []string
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
			if row.URI == req.GetUrl() && row.Topic == paidTopic && row.ID != "" {
				ids = append(ids, row.ID)
			}
		}
		if !page.PageInfo.HasNextPage {
			return ids, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if page.PageInfo.EndCursor == "" || page.PageInfo.EndCursor == after {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		after = page.PageInfo.EndCursor
	}
}
