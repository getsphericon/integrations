package shopify

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// orderTopics are the webhook topics of the orders subscription. orders/updated also reports refunds
// and cancellation; the topics of those alone say nothing more.
var orderTopics = []struct{ header, name string }{
	{"orders/paid", "ORDERS_PAID"},
	{"orders/updated", "ORDERS_UPDATED"},
}

// orderReference is the kind of a Notification reference that names an order.
const orderReference = "order"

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

// mayBePaid tells whether a financial status, of either API, can be one of an order the store received
// money for.
func mayBePaid(status string) bool {
	switch strings.ToLower(status) {
	case "paid", "partially_paid", "partially_refunded", "refunded":
		return true
	}
	return false
}

// wasPaid tells whether the order is one that was paid. A partially paid one is a deposit, or an order
// an edit added to after its payment: it counts once money of it was returned or it was cancelled, so
// that neither is lost.
func (o historicalOrder) wasPaid() bool {
	if !mayBePaid(o.DisplayFinancialStatus) {
		return false
	}
	if !strings.EqualFold(o.DisplayFinancialStatus, "partially_paid") || !o.CancelledAt.IsZero() {
		return true
	}
	return slices.ContainsFunc(o.Refunds, func(refund historicalRefund) bool {
		total, reason := refund.total(o.TotalReceivedSet.ShopMoney.CurrencyCode)
		return total != "" || reason != 0
	})
}

// normalized is a paid order as it stands now, or the reason the contract cannot have it. It takes all
// pages of the lines and refunds to be read.
func (o historicalOrder) normalized() (*v1.Order, v1.SkippedRecordReason) {
	received := o.TotalReceivedSet.ShopMoney
	if !orderID.MatchString(o.ID) || o.ProcessedAt.IsZero() || o.UpdatedAt.IsZero() || o.LineItems == nil || received.CurrencyCode == "" {
		return nil, invalid
	}
	if !currencyCode.MatchString(received.CurrencyCode) {
		return nil, unrepresentable
	}
	// The money received, as the order's total price keeps what an edit added and removed again, and
	// counts what a deposit leaves to be paid.
	total, reason := amount(received.Amount)
	if reason != 0 {
		return nil, reason
	}
	order := &v1.Order{
		ExternalId: o.ID, OccurredAt: timestamp(o.ProcessedAt), UpdatedAt: timestamp(o.UpdatedAt),
		Currency: received.CurrencyCode, Total: total, Email: o.Email,
	}
	if !o.CancelledAt.IsZero() {
		order.CancelledAt = timestamp(o.CancelledAt)
	}
	refunded := make(map[string]int64)
	for _, refund := range o.Refunds {
		for _, line := range refund.RefundLineItems.Nodes {
			refunded[line.LineItem.ID] += line.Quantity
		}
	}
	for _, line := range o.LineItems.Nodes {
		// The units that stand: those an edit removed are gone, and a refund takes none away.
		quantity := line.CurrentQuantity + refunded[line.ID]
		money := line.OriginalUnitPriceSet.ShopMoney
		price, reason := amount(money.Amount)
		if quantity < 1 || reason != 0 || money.CurrencyCode != order.Currency {
			continue
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: line.Product.ID, VariantId: line.Variant.ID,
			Name: line.Title, Sku: line.SKU, Quantity: strconv.FormatInt(quantity, 10), UnitPrice: price,
		})
	}
	for _, refund := range o.Refunds {
		total, reason := refund.total(order.Currency)
		if reason != 0 {
			return nil, reason
		}
		if total == "" {
			continue
		}
		if !refundID.MatchString(refund.ID) || refund.CreatedAt.IsZero() {
			return nil, invalid
		}
		order.Refunds = append(order.Refunds, &v1.OrderRefund{ExternalId: refund.ID, OccurredAt: timestamp(refund.CreatedAt), Total: total})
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
func (r historicalRefund) total(currency string) (string, v1.SkippedRecordReason) {
	sum, decimals := new(big.Rat), 0
	for _, transaction := range r.Transactions.Nodes {
		if !strings.EqualFold(transaction.Kind, "refund") {
			continue
		}
		switch strings.ToLower(transaction.Status) {
		case "pending", "awaiting_response", "unknown":
			return "", 0
		case "success":
		default:
			continue
		}
		money := transaction.AmountSet.ShopMoney
		value, reason := amount(money.Amount)
		if reason != 0 {
			return "", reason
		}
		if money.CurrencyCode != currency {
			return "", invalid
		}
		part, _ := new(big.Rat).SetString(value)
		sum.Add(sum, part)
		if _, fraction, found := strings.Cut(value, "."); found {
			decimals = max(decimals, len(fraction))
		}
	}
	if sum.Sign() == 0 {
		return "", 0
	}
	return amount(sum.FloatString(decimals))
}

// amount is a decimal without trailing zeros, or the reason it cannot be reported.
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

// VerifyCallback names the order a webhook is about. The body says neither what the store received
// for it nor which units an edit removed, so ResolveNotification reads the order.
func (*Adapter) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	shop, secret := req.GetAccount().GetId(), req.GetAccount().GetOauthClient().GetClientSecret()
	if req.GetMethod() != http.MethodPost || req.GetExpectedUrl() == "" || req.GetUrl() != req.GetExpectedUrl() ||
		!shopDomain.MatchString(shop) || callbackHeader(req, "X-Shopify-Shop-Domain") != shop ||
		secret == "" || !validHMAC(req.GetBody(), callbackHeader(req, "X-Shopify-Hmac-Sha256"), secret) {
		return response, nil
	}
	topic := callbackHeader(req, "X-Shopify-Topic")
	if !slices.ContainsFunc(orderTopics, func(t struct{ header, name string }) bool { return t.header == topic }) {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		return response, nil
	}
	var input struct {
		ID              string `json:"admin_graphql_api_id"`
		FinancialStatus string `json:"financial_status"`
	}
	if err := json.Unmarshal(req.GetBody(), &input); err != nil || !orderID.MatchString(input.ID) {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		return response, nil
	}
	if input.FinancialStatus != "" && !mayBePaid(input.FinancialStatus) {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		return response, nil
	}
	// Shopify gives the webhooks of two topics for one action the same event id, whatever they carry,
	// so what a delivery carries identifies it.
	sum := sha256.Sum256(req.GetBody())
	response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	response.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		NotificationReferences: []*v1.NotificationReference{{
			Kind: orderReference, Id: input.ID, DeliveryId: "order:" + hex.EncodeToString(sum[:]),
		}},
	}}
	return response, nil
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
