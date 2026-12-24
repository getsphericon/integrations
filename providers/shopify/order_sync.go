package shopify

import (
	"context"
	"strconv"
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
      id processedAt updatedAt email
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
	UpdatedAt     time.Time
	TotalPriceSet shopMoney
	LineItems     *orderLines
}

type orderGraphQLData struct {
	Orders *struct {
		Nodes    []historicalOrder
		PageInfo pageInfo
	}
	Order *struct{ LineItems *orderLines }
}

func (a *Adapter) readOrderPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	cursor := string(req.GetCheckpoint())
	if window == nil {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	filter := "financial_status:paid"
	if window.GetOccurredBefore() != "" {
		before, err := time.Parse(time.RFC3339Nano, window.GetOccurredBefore())
		if err != nil {
			return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
		}
		filter += " processed_at:<'" + before.UTC().Format(time.RFC3339Nano) + "'"
	}
	reconcile := window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
	if !reconcile && window.GetOccurredBefore() == "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	if reconcile {
		updated, ok := updatedFilter(window)
		if !ok {
			return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
		}
		filter += " " + updated
	}
	page, issue, err := graphql[orderGraphQLData](ctx, a, req.GetOauth(), ordersQuery, map[string]any{"after": cursorValue(cursor), "filter": filter})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if page.Orders == nil {
		return nil, errResponse
	}
	list := page.Orders
	out := &v1.ReadImportPageResponse{Complete: !list.PageInfo.HasNextPage}
	if list.PageInfo.HasNextPage {
		if list.PageInfo.EndCursor == "" || list.PageInfo.EndCursor == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(list.PageInfo.EndCursor)
	}
	for _, row := range list.Nodes {
		order, issue, err := a.normalizeHistoricalOrder(ctx, req.GetOauth(), row)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{
			Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
				Operation: &v1.EventSourceResult_Order{Order: order},
			}},
		})
	}
	return out, nil
}

func (a *Adapter) normalizeHistoricalOrder(ctx context.Context, req *v1.OAuthConnection, row historicalOrder) (*v1.Order, v1.CheckIssue, error) {
	total := row.TotalPriceSet.ShopMoney
	if !orderID.MatchString(row.ID) || row.ProcessedAt.IsZero() || row.UpdatedAt.IsZero() || !currencyCode.MatchString(total.CurrencyCode) ||
		!money.MatchString(total.Amount) || row.LineItems == nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	order := &v1.Order{
		ExternalId: row.ID, Email: row.Email, OccurredAt: row.ProcessedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Currency:  total.CurrencyCode, Total: total.Amount,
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
				Name: line.Title, Sku: line.SKU, Quantity: strconv.FormatInt(line.Quantity, 10), UnitPrice: price.Amount,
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
		page, issue, err := graphql[orderGraphQLData](ctx, a, req, orderLinesQuery, map[string]any{"id": row.ID, "after": cursor})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		if page.Order == nil || page.Order.LineItems == nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		lines = page.Order.LineItems
	}
}

// updatedFilter is the search query of the records that changed in the window's period, when it
// names one.
func updatedFilter(window *v1.ImportReadWindow) (string, bool) {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return "", false
	}
	return "updated_at:>='" + from.UTC().Format(time.RFC3339Nano) + "' updated_at:<'" + until.UTC().Format(time.RFC3339Nano) + "'", true
}
