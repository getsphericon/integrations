package shopify

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/orderfact"
)

// orderTopics are the webhook topics of the orders subscription. orders/updated carries the whole order
// with its refunds and cancellation; the topics of those alone carry too little or nothing more.
var orderTopics = []struct{ header, name string }{
	{"orders/paid", "ORDERS_PAID"},
	{"orders/updated", "ORDERS_UPDATED"},
}

var (
	orderID      = regexp.MustCompile(`^gid://shopify/Order/[1-9][0-9]*$`)
	refundID     = regexp.MustCompile(`^gid://shopify/Refund/[1-9][0-9]*$`)
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

const (
	invalid         = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID
	unrepresentable = v1.SkippedRecordReason_SKIPPED_RECORD_REASON_UNREPRESENTABLE
)

// sourceOrder is an order as a webhook posts it or as the Admin API answers it, so that both become
// the same fact.
type sourceOrder struct {
	id, email, currency, total    string
	processed, updated, cancelled time.Time
	lines                         []sourceLine
	refunds                       []sourceRefund
}

type sourceLine struct {
	productID, variantID, name, sku, price, currency string
	quantity                                         int64
}

type sourceRefund struct {
	id           string
	created      time.Time
	transactions []sourceTransaction
}

type sourceTransaction struct{ kind, status, amount, currency string }

// wasPaid tells whether a financial status, of either API, is one of an order that was paid.
func wasPaid(status string) bool {
	switch strings.ToLower(status) {
	case "paid", "partially_refunded", "refunded":
		return true
	}
	return false
}

// normalized is a paid order as it stands now, or the reason the contract cannot have it.
func (o sourceOrder) normalized() (*v1.Order, v1.SkippedRecordReason) {
	if !orderID.MatchString(o.id) || o.processed.IsZero() || o.updated.IsZero() || o.currency == "" {
		return nil, invalid
	}
	if !currencyCode.MatchString(o.currency) {
		return nil, unrepresentable
	}
	total, reason := amount(o.total)
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		ExternalId: o.id, OccurredAt: timestamp(o.processed), UpdatedAt: timestamp(o.updated),
		Currency: o.currency, Total: total, Email: o.email,
	}
	if !o.cancelled.IsZero() {
		order.CancelledAt = timestamp(o.cancelled)
	}
	for _, line := range o.lines {
		price, reason := amount(line.price)
		if reason != 0 {
			return nil, reason
		}
		if line.quantity < 1 || line.currency != o.currency {
			return nil, invalid
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: line.productID, VariantId: line.variantID,
			Name: line.name, Sku: line.sku, Quantity: strconv.FormatInt(line.quantity, 10), UnitPrice: price,
		})
	}
	for _, refund := range o.refunds {
		total, reason := refund.total(o.currency)
		if reason != 0 {
			return nil, reason
		}
		if total == "" {
			continue
		}
		if !refundID.MatchString(refund.id) || refund.created.IsZero() {
			return nil, invalid
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{ExternalId: refund.id, OccurredAt: timestamp(refund.created), Total: total})
	}
	slices.SortFunc(order.Refunds, func(a, b *v1.OrderRefund) int {
		// By the number the id ends with.
		return cmp.Or(cmp.Compare(len(a.ExternalId), len(b.ExternalId)), strings.Compare(a.ExternalId, b.ExternalId))
	})
	return order, 0
}

// total is the money the refund returned: the sum of its successful refund transactions. It is empty
// while one of them is pending, as the sum would then still grow, and for a refund that returned none,
// such as one that only restocks.
func (r sourceRefund) total(currency string) (string, v1.SkippedRecordReason) {
	sum, decimals := new(big.Rat), 0
	var foreign bool
	for _, transaction := range r.transactions {
		if !strings.EqualFold(transaction.kind, "refund") {
			continue
		}
		switch strings.ToLower(transaction.status) {
		case "pending", "awaiting_response", "unknown":
			return "", 0
		case "success":
		default:
			continue
		}
		// A webhook gives a transaction of an order paid in another currency in that currency only.
		foreign = foreign || transaction.currency != currency
		value, reason := amount(transaction.amount)
		if reason != 0 {
			return "", reason
		}
		part, _ := new(big.Rat).SetString(value)
		sum.Add(sum, part)
		if _, fraction, found := strings.Cut(value, "."); found {
			decimals = max(decimals, len(fraction))
		}
	}
	switch {
	case sum.Sign() == 0:
		return "", 0
	case foreign:
		return "", unrepresentable
	}
	return amount(sum.FloatString(decimals))
}

// amount is a decimal without trailing zeros, as the two APIs write the same money differently, or the
// reason it cannot be reported.
func amount(value string) (string, v1.SkippedRecordReason) {
	switch {
	case money.MatchString(value):
		if strings.Contains(value, ".") {
			value = strings.TrimRight(strings.TrimRight(value, "0"), ".")
		}
		return value, 0
	case money.MatchString(strings.TrimPrefix(value, "-")):
		return "", unrepresentable
	default:
		return "", invalid
	}
}

func timestamp(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// webhookOrder is the REST order a webhook posts, with the fields the subscription asks for.
type webhookOrder struct {
	ID              string    `json:"admin_graphql_api_id"`
	ProcessedAt     time.Time `json:"processed_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	CancelledAt     time.Time `json:"cancelled_at"`
	Currency        string    `json:"currency"`
	Total           string    `json:"total_price"`
	Email           string    `json:"email"`
	FinancialStatus string    `json:"financial_status"`
	Lines           []struct {
		ProductID json.Number `json:"product_id"`
		VariantID json.Number `json:"variant_id"`
		Name      string      `json:"title"`
		SKU       string      `json:"sku"`
		Quantity  int64       `json:"quantity"`
		Price     string      `json:"price"`
	} `json:"line_items"`
	Refunds []struct {
		ID           json.Number `json:"id"`
		CreatedAt    time.Time   `json:"created_at"`
		Transactions []struct {
			Kind     string `json:"kind"`
			Status   string `json:"status"`
			Amount   string `json:"amount"`
			Currency string `json:"currency"`
		} `json:"transactions"`
	} `json:"refunds"`
}

func (*Adapter) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	oauth := req.GetOauth()
	secret := oauth.GetClientSecret()
	if req.GetMethod() != http.MethodPost || oauth.GetExpectedUrl() == "" || req.GetUrl() != oauth.GetExpectedUrl() ||
		!shopDomain.MatchString(oauth.GetAccount()) || callbackHeader(req, "X-Shopify-Shop-Domain") != oauth.GetAccount() ||
		secret == "" || !validHMAC(req.GetBody(), callbackHeader(req, "X-Shopify-Hmac-Sha256"), secret) {
		return response, nil
	}
	topic := callbackHeader(req, "X-Shopify-Topic")
	if !slices.ContainsFunc(orderTopics, func(t struct{ header, name string }) bool { return t.header == topic }) {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		return response, nil
	}
	var input webhookOrder
	if err := json.Unmarshal(req.GetBody(), &input); err != nil || !orderID.MatchString(input.ID) {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		return response, nil
	}
	// Failures in a row remove the subscription, so an order that is not a paid fact, or one this body
	// cannot state, is not one. The import reads the latter from the Admin API.
	response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	if !wasPaid(input.FinancialStatus) {
		return response, nil
	}
	order, _ := input.source().normalized()
	if order == nil {
		return response, nil
	}
	// Shopify gives the webhooks of two topics for one action the same event id, whatever they carry,
	// so what a delivery carries identifies it.
	deliveryID, err := orderfact.DeliveryID(order)
	if err != nil {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE
		return response, nil
	}
	response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	response.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}},
		DeliveryId: deliveryID,
	}}
	return response, nil
}

func (o webhookOrder) source() sourceOrder {
	order := sourceOrder{
		id: o.ID, email: o.Email, currency: o.Currency, total: o.Total,
		processed: o.ProcessedAt, updated: o.UpdatedAt, cancelled: o.CancelledAt,
	}
	for _, line := range o.Lines {
		order.lines = append(order.lines, sourceLine{
			productID: gid("Product", line.ProductID), variantID: gid("ProductVariant", line.VariantID),
			name: line.Name, sku: line.SKU, quantity: line.Quantity, price: line.Price, currency: o.Currency,
		})
	}
	for _, refund := range o.Refunds {
		row := sourceRefund{id: gid("Refund", refund.ID), created: refund.CreatedAt}
		for _, t := range refund.Transactions {
			row.transactions = append(row.transactions, sourceTransaction{t.Kind, t.Status, t.Amount, t.Currency})
		}
		order.refunds = append(order.refunds, row)
	}
	return order
}

func gid(resource string, id json.Number) string {
	if id == "" {
		return ""
	}
	return "gid://shopify/" + resource + "/" + id.String()
}

func validHMAC(body []byte, signature, secret string) bool {
	provided, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	expected := hmac.New(sha256.New, []byte(secret))
	_, _ = expected.Write(body)
	return hmac.Equal(provided, expected.Sum(nil))
}

func callbackHeader(req *v1.VerifyCallbackRequest, name string) string {
	var value string
	var found bool
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), name) {
			if found || len(header.GetValues()) != 1 {
				return ""
			}
			value, found = string(header.GetValues()[0]), true
		}
	}
	return value
}
