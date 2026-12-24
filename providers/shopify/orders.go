package shopify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const paidTopic = "ORDERS_PAID"

var (
	orderID      = regexp.MustCompile(`^gid://shopify/Order/[1-9][0-9]*$`)
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	money        = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
)

type paidOrder struct {
	ID              string    `json:"admin_graphql_api_id"`
	ProcessedAt     time.Time `json:"processed_at"`
	UpdatedAt       time.Time `json:"updated_at"`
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
	if callbackHeader(req, "X-Shopify-Topic") != "orders/paid" {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		return response, nil
	}
	var input paidOrder
	if err := json.Unmarshal(req.GetBody(), &input); err != nil {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		return response, nil
	}
	order := input.normalized()
	if order == nil {
		response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		return response, nil
	}
	response.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	response.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		Operations: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}},
		DeliveryId: callbackHeader(req, "X-Shopify-Event-Id"),
	}}
	return response, nil
}

func (o paidOrder) normalized() *v1.Order {
	if !orderID.MatchString(o.ID) || o.ProcessedAt.IsZero() || o.UpdatedAt.IsZero() || o.FinancialStatus != "paid" ||
		!currencyCode.MatchString(o.Currency) || !money.MatchString(o.Total) {
		return nil
	}
	order := &v1.Order{
		ExternalId: o.ID, OccurredAt: o.ProcessedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt: o.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Currency:  o.Currency, Total: o.Total, Email: o.Email,
	}
	for _, line := range o.Lines {
		if line.Quantity < 1 || !money.MatchString(line.Price) {
			return nil
		}
		order.Lines = append(order.Lines, &v1.OrderLine{
			ProductId: gid("Product", line.ProductID), VariantId: gid("ProductVariant", line.VariantID),
			Name: line.Name, Sku: line.SKU, Quantity: strconv.FormatInt(line.Quantity, 10), UnitPrice: line.Price,
		})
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
