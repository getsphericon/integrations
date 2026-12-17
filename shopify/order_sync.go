package shopify

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const orderLinePage = `{
  nodes {
    product { id }
    variant { id }
    title sku quantity
    originalUnitPriceSet { shopMoney { amount currencyCode } }
  }
  pageInfo { hasNextPage endCursor }
}`

const ordersQuery = `query Orders($after: String, $filter: String!) {
  orders(first: 5, after: $after, sortKey: ID, query: $filter) {
    nodes {
      id processedAt email
      totalPriceSet { shopMoney { amount currencyCode } }
      lineItems(first: 10) ` + orderLinePage + `
    }
    pageInfo { hasNextPage endCursor }
  }
}`

const orderLinesQuery = `query OrderLines($id: ID!, $after: String) {
  order(id: $id) {
    lineItems(first: 25, after: $after) ` + orderLinePage + `
  }
}`

type shopMoney struct {
	ShopMoney struct{ Amount, CurrencyCode string }
}

type orderLines struct {
	Nodes []struct {
		Product, Variant     struct{ ID string }
		Title, SKU           string
		Quantity             int64
		OriginalUnitPriceSet shopMoney
	}
	PageInfo pageInfo
}

type historicalOrder struct {
	ID, Email     string
	ProcessedAt   time.Time
	TotalPriceSet shopMoney
	LineItems     *orderLines
}

type orderGraphQLResponse struct {
	Data struct {
		Orders *struct {
			Nodes    []historicalOrder
			PageInfo pageInfo
		}
		Order *struct{ LineItems *orderLines }
	}
	Errors []struct {
		Extensions struct{ Code string }
	}
}

func (a *Adapter) ListOrders(ctx context.Context, req *v1.ListOrdersRequest) (*v1.ListOrdersResponse, error) {
	filter := "financial_status:paid"
	if req.GetBefore() != "" {
		before, err := time.Parse(time.RFC3339Nano, req.GetBefore())
		if err != nil {
			return &v1.ListOrdersResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
		}
		filter += " processed_at:<'" + before.UTC().Format(time.RFC3339Nano) + "'"
	}
	reconcile := req.GetUpdatedAfter() != "" || req.GetUpdatedBefore() != ""
	if reconcile {
		after, afterErr := time.Parse(time.RFC3339Nano, req.GetUpdatedAfter())
		before, beforeErr := time.Parse(time.RFC3339Nano, req.GetUpdatedBefore())
		if afterErr != nil || beforeErr != nil || !after.Before(before) {
			return &v1.ListOrdersResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
		}
		filter += " updated_at:>='" + after.UTC().Format(time.RFC3339Nano) +
			"' updated_at:<'" + before.UTC().Format(time.RFC3339Nano) + "'"
	}
	page, issue, err := a.orderGraphQL(ctx, req, ordersQuery, map[string]any{"after": cursorValue(req.GetPageToken()), "filter": filter})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ListOrdersResponse{Issue: issue}, err
	}
	if page.Data.Orders == nil {
		return nil, errResponse
	}
	list := page.Data.Orders
	out := &v1.ListOrdersResponse{UpdatedWindowApplied: reconcile}
	if list.PageInfo.HasNextPage {
		if list.PageInfo.EndCursor == "" || list.PageInfo.EndCursor == req.GetPageToken() {
			return nil, errResponse
		}
		out.NextPageToken = list.PageInfo.EndCursor
	}
	for _, row := range list.Nodes {
		order, issue, err := a.normalizeHistoricalOrder(ctx, req, row)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ListOrdersResponse{Issue: issue}, err
		}
		out.Orders = append(out.Orders, order)
	}
	return out, nil
}

func (a *Adapter) normalizeHistoricalOrder(ctx context.Context, req *v1.ListOrdersRequest, row historicalOrder) (*v1.Order, v1.CheckIssue, error) {
	total := row.TotalPriceSet.ShopMoney
	if !orderID.MatchString(row.ID) || row.ProcessedAt.IsZero() || !currencyCode.MatchString(total.CurrencyCode) ||
		!money.MatchString(total.Amount) || row.LineItems == nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	order := &v1.Order{
		ExternalId: row.ID, Email: row.Email, OccurredAt: row.ProcessedAt.UTC().Format(time.RFC3339Nano),
		Currency: total.CurrencyCode, Total: total.Amount,
	}
	lines := row.LineItems
	seen := make(map[string]bool)
	for {
		for _, line := range lines.Nodes {
			price := line.OriginalUnitPriceSet.ShopMoney
			if line.Quantity < 1 || price.CurrencyCode != order.Currency || !money.MatchString(price.Amount) {
				return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
			}
			order.Lines = append(order.Lines, &v1.OrderLine{
				ProductId: line.Product.ID, VariantId: line.Variant.ID,
				Name: line.Title, Sku: line.SKU, Quantity: line.Quantity, UnitPrice: price.Amount,
			})
		}
		if !lines.PageInfo.HasNextPage {
			return order, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		cursor := lines.PageInfo.EndCursor
		if cursor == "" || seen[cursor] {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		seen[cursor] = true
		page, issue, err := a.orderGraphQL(ctx, req, orderLinesQuery, map[string]any{"id": row.ID, "after": cursor})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		if page.Data.Order == nil || page.Data.Order.LineItems == nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		lines = page.Data.Order.LineItems
	}
}

func (a *Adapter) orderGraphQL(ctx context.Context, req *v1.ListOrdersRequest, query string, variables map[string]any) (orderGraphQLResponse, v1.CheckIssue, error) {
	var body orderGraphQLResponse
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return body, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	issue, err := a.request(ctx, req.GetAccount(), graphqlPath, "application/json", req.GetAccessToken(), bytes.NewReader(payload), &body)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return body, issue, err
	}
	for _, failure := range body.Errors {
		if failure.Extensions.Code == "ACCESS_DENIED" {
			return body, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
		}
	}
	if len(body.Errors) != 0 {
		return body, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return body, issue, nil
}
