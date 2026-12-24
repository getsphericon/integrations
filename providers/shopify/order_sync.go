package shopify

import (
	"context"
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

const refundTransactionPage = `{
  nodes { kind status amountSet { shopMoney { amount currencyCode } } }
  pageInfo { hasNextPage endCursor }
}`

const ordersQuery = `query Orders($after: String, $filter: String!) {
  orders(first: 5, after: $after, sortKey: ID, query: $filter) {
    nodes {
      id processedAt updatedAt cancelledAt email displayFinancialStatus
      totalPriceSet { shopMoney { amount currencyCode } }
      lineItems(first: 10) ` + orderLinePage + `
      refunds { id createdAt transactions(first: 5) ` + refundTransactionPage + ` }
    }
    pageInfo { hasNextPage endCursor }
  }
}`

const orderLinesQuery = `query OrderLines($id: ID!, $after: String) {
  order(id: $id) {
    lineItems(first: 25, after: $after) ` + orderLinePage + `
  }
}`

const refundTransactionsQuery = `query RefundTransactions($id: ID!, $after: String) {
  node(id: $id) {
    ... on Refund { transactions(first: 25, after: $after) ` + refundTransactionPage + ` }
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

type refundTransactions struct {
	Nodes []struct {
		Kind, Status string
		AmountSet    shopMoney
	}
	PageInfo pageInfo
}

type historicalRefund struct {
	ID           string
	CreatedAt    time.Time
	Transactions *refundTransactions
}

type historicalOrder struct {
	ID, Email, DisplayFinancialStatus string
	ProcessedAt, UpdatedAt            time.Time
	CancelledAt                       time.Time
	TotalPriceSet                     shopMoney
	LineItems                         *orderLines
	Refunds                           []historicalRefund
}

type orderGraphQLData struct {
	Orders *struct {
		Nodes    []historicalOrder
		PageInfo pageInfo
	}
	Order *struct{ LineItems *orderLines }
	Node  *struct{ Transactions *refundTransactions }
}

func (a *Adapter) readOrderPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	cursor := string(req.GetCheckpoint())
	if window == nil {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	// Every status of an order that was paid, a cancelled one included.
	filter := "(financial_status:paid OR financial_status:partially_refunded OR financial_status:refunded)"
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
		// The search index can be behind the order.
		if !wasPaid(row.DisplayFinancialStatus) {
			continue
		}
		source, issue, err := a.historicalSource(ctx, req.GetOauth(), row)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		order, reason := source.normalized()
		if order == nil {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: row.ID, Reason: reason},
			}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{
			Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
				Operation: &v1.EventSourceResult_Order{Order: order},
			}},
		})
	}
	return out, nil
}

// historicalSource reads the rest of an order's lines and refund transactions. An order the answer
// gives no lines of is returned empty, so that it is skipped as invalid.
func (a *Adapter) historicalSource(ctx context.Context, req *v1.OAuthConnection, row historicalOrder) (sourceOrder, v1.CheckIssue, error) {
	total := row.TotalPriceSet.ShopMoney
	order := sourceOrder{
		id: row.ID, email: row.Email, currency: total.CurrencyCode, total: total.Amount,
		processed: row.ProcessedAt, updated: row.UpdatedAt, cancelled: row.CancelledAt,
	}
	if row.LineItems == nil {
		return sourceOrder{}, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	lines := *row.LineItems
	issue, err := readRest(lines.PageInfo, func() {
		for _, line := range lines.Nodes {
			price := line.OriginalUnitPriceSet.ShopMoney
			order.lines = append(order.lines, sourceLine{
				productID: line.Product.ID, variantID: line.Variant.ID, name: line.Title, sku: line.SKU,
				quantity: line.Quantity, price: price.Amount, currency: price.CurrencyCode,
			})
		}
	}, func(cursor string) (pageInfo, v1.CheckIssue, error) {
		page, issue, err := graphql[orderGraphQLData](ctx, a, req, orderLinesQuery, map[string]any{"id": row.ID, "after": cursor})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return pageInfo{}, issue, err
		}
		if page.Order == nil || page.Order.LineItems == nil {
			return pageInfo{}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		lines = *page.Order.LineItems
		return lines.PageInfo, issue, nil
	})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return sourceOrder{}, issue, err
	}
	for _, refund := range row.Refunds {
		if refund.Transactions == nil {
			return sourceOrder{}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		read := sourceRefund{id: refund.ID, created: refund.CreatedAt}
		transactions := *refund.Transactions
		issue, err := readRest(transactions.PageInfo, func() {
			for _, t := range transactions.Nodes {
				money := t.AmountSet.ShopMoney
				read.transactions = append(read.transactions, sourceTransaction{t.Kind, t.Status, money.Amount, money.CurrencyCode})
			}
		}, func(cursor string) (pageInfo, v1.CheckIssue, error) {
			page, issue, err := graphql[orderGraphQLData](ctx, a, req, refundTransactionsQuery, map[string]any{"id": refund.ID, "after": cursor})
			if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
				return pageInfo{}, issue, err
			}
			if page.Node == nil || page.Node.Transactions == nil {
				return pageInfo{}, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
			}
			transactions = *page.Node.Transactions
			return transactions.PageInfo, issue, nil
		})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return sourceOrder{}, issue, err
		}
		order.refunds = append(order.refunds, read)
	}
	return order, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// readRest takes the rows of a connection's first page and reads and takes those of the next ones.
func readRest(page pageInfo, take func(), next func(cursor string) (pageInfo, v1.CheckIssue, error)) (v1.CheckIssue, error) {
	seen := make(map[string]bool)
	for {
		take()
		if !page.HasNextPage {
			return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		if page.EndCursor == "" || seen[page.EndCursor] {
			return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		seen[page.EndCursor] = true
		following, issue, err := next(page.EndCursor)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, err
		}
		page = following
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
