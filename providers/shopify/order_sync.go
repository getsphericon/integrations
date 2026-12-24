package shopify

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const orderLinePage = `{
  nodes {
    id
    product { id }
    variant { id }
    title sku currentQuantity
    originalUnitPriceSet { shopMoney { amount currencyCode } }
  }
  pageInfo { hasNextPage endCursor }
}`

const refundTransactionPage = `{
  nodes { kind status amountSet { shopMoney { amount currencyCode } } }
  pageInfo { hasNextPage endCursor }
}`

const refundLinePage = `{
  nodes { quantity lineItem { id } }
  pageInfo { hasNextPage endCursor }
}`

const orderFields = `{
  id processedAt updatedAt cancelledAt email displayFinancialStatus
  totalReceivedSet { shopMoney { amount currencyCode } }
  lineItems(first: 10) ` + orderLinePage + `
  refunds {
    id createdAt
    transactions(first: 5) ` + refundTransactionPage + `
    refundLineItems(first: 5) ` + refundLinePage + `
  }
}`

const ordersQuery = `query Orders($after: String, $filter: String!) {
  orders(first: 5, after: $after, sortKey: ID, query: $filter) {
    nodes ` + orderFields + `
    pageInfo { hasNextPage endCursor }
  }
}`

const orderQuery = `query Order($id: ID!) {
  order(id: $id) ` + orderFields + `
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

const refundLinesQuery = `query RefundLines($id: ID!, $after: String) {
  node(id: $id) {
    ... on Refund { refundLineItems(first: 25, after: $after) ` + refundLinePage + ` }
  }
}`

type shopMoney struct {
	ShopMoney struct{ Amount, CurrencyCode string }
}

type orderLine struct {
	ID                   string
	Product, Variant     struct{ ID string }
	Title, SKU           string
	CurrentQuantity      int64
	OriginalUnitPriceSet shopMoney
}

type refundTransaction struct {
	Kind, Status string
	AmountSet    shopMoney
}

type refundLine struct {
	Quantity int64
	LineItem struct{ ID string }
}

// connection is a page of rows of an order.
type connection[T any] struct {
	Nodes    []T
	PageInfo pageInfo
}

type historicalRefund struct {
	ID              string
	CreatedAt       time.Time
	Transactions    *connection[refundTransaction]
	RefundLineItems *connection[refundLine]
}

type historicalOrder struct {
	ID, Email, DisplayFinancialStatus string
	ProcessedAt, UpdatedAt            time.Time
	CancelledAt                       time.Time
	TotalReceivedSet                  shopMoney
	LineItems                         *connection[orderLine]
	Refunds                           []historicalRefund
}

type orderGraphQLData struct {
	Orders *struct {
		Nodes    []historicalOrder
		PageInfo pageInfo
	}
	Order *historicalOrder
	Node  *struct {
		Transactions    *connection[refundTransaction]
		RefundLineItems *connection[refundLine]
	}
}

func (a *Adapter) readOrderPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	cursor := string(req.GetCheckpoint())
	if window == nil {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	// Every status of an order that money was received for, a cancelled one included.
	filter := "(financial_status:paid OR financial_status:partially_paid OR financial_status:partially_refunded OR financial_status:refunded)"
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
		if !mayBePaid(row.DisplayFinancialStatus) {
			continue
		}
		issue, err := a.readRest(ctx, req.GetOauth(), &row)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		if !row.wasPaid() {
			continue
		}
		order, reason := row.normalized()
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

// ResolveNotification reads the order a webhook named, as the import reads it. An order of more than
// 60 days ago is not found without the read_all_orders scope.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	if reference.GetKind() != orderReference || !orderID.MatchString(reference.GetId()) {
		return nil, errResponse
	}
	data, issue, err := graphql[orderGraphQLData](ctx, a, req.GetOauth(), orderQuery, map[string]any{"id": reference.GetId()})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	row := data.Order
	if row == nil {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
		}}, nil
	}
	if row.ID != reference.GetId() {
		return nil, errResponse
	}
	if issue, err = a.readRest(ctx, req.GetOauth(), row); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if !row.wasPaid() {
		return ignore("the order was not paid"), nil
	}
	order, _ := row.normalized()
	if order == nil {
		// The import names it.
		return ignore("the order cannot be recorded"), nil
	}
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: order}}), nil
}

func ignore(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func operations(item *v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{item}},
	}}
}

// readRest reads the further pages of an order's lines and of its refunds' transactions and lines.
func (a *Adapter) readRest(ctx context.Context, req *v1.OAuthConnection, row *historicalOrder) (v1.CheckIssue, error) {
	issue, err := readPages(ctx, a, req, row.LineItems, orderLinesQuery, row.ID, func(data orderGraphQLData) *connection[orderLine] {
		if data.Order == nil {
			return nil
		}
		return data.Order.LineItems
	})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return issue, err
	}
	for _, refund := range row.Refunds {
		if refund.Transactions == nil || refund.RefundLineItems == nil {
			return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		issue, err := readPages(ctx, a, req, refund.Transactions, refundTransactionsQuery, refund.ID, func(data orderGraphQLData) *connection[refundTransaction] {
			if data.Node == nil {
				return nil
			}
			return data.Node.Transactions
		})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, err
		}
		issue, err = readPages(ctx, a, req, refund.RefundLineItems, refundLinesQuery, refund.ID, func(data orderGraphQLData) *connection[refundLine] {
			if data.Node == nil {
				return nil
			}
			return data.Node.RefundLineItems
		})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, err
		}
	}
	return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// readPages appends to a connection's first page the rows of the following ones. An absent connection
// has none.
func readPages[T any](ctx context.Context, a *Adapter, req *v1.OAuthConnection, rows *connection[T], query, id string,
	of func(orderGraphQLData) *connection[T]) (v1.CheckIssue, error) {
	if rows == nil {
		return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	seen := make(map[string]bool)
	for rows.PageInfo.HasNextPage {
		cursor := rows.PageInfo.EndCursor
		if cursor == "" || seen[cursor] {
			return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		seen[cursor] = true
		data, issue, err := graphql[orderGraphQLData](ctx, a, req, query, map[string]any{"id": id, "after": cursor})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return issue, err
		}
		next := of(data)
		if next == nil {
			return v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		rows.Nodes, rows.PageInfo = append(rows.Nodes, next.Nodes...), next.PageInfo
	}
	return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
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
