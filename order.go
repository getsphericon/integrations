package integrations

import (
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var decimalAmount = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)

func positiveDecimal(value string) bool {
	return decimalAmount.MatchString(value) && strings.Trim(value, "0.") != ""
}

// validFacts tells whether every order and every deal among the operations is whole.
func validFacts(operations ...*v1.EventSourceResult) bool {
	return !slices.ContainsFunc(operations, func(operation *v1.EventSourceResult) bool {
		order := operation.GetOrder()
		return (order != nil && !validOrder(order)) || !validDeal(operation.GetTrack())
	})
}

// validOrder tells whether an order has what a caller compares it by: the time it was last changed, a positive
// quantity of each line, and an id and a positive amount of each refund.
func validOrder(order *v1.Order) bool {
	if _, err := time.Parse(time.RFC3339Nano, order.GetUpdatedAt()); err != nil {
		return false
	}
	return !slices.ContainsFunc(order.GetLines(), func(line *v1.OrderLine) bool { return !positiveDecimal(line.GetQuantity()) }) &&
		!slices.ContainsFunc(order.GetRefunds(), func(refund *v1.OrderRefund) bool {
			return refund.GetExternalId() == "" || !positiveDecimal(refund.GetTotal())
		})
}
