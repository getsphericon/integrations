package billing_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/getsphericon/integrations/internal/billing"
)

func TestAmount(t *testing.T) {
	own := billing.Digits{"ISK": 2, "MGA": 0}
	for _, test := range []struct {
		digits billing.Digits
		minor  int64
		code   string
		want   json.Number
	}{
		{nil, 2905, "EUR", "29.05"},
		{nil, 5, "EUR", "0.05"},
		{nil, 0, "EUR", "0.00"},
		{nil, -5, "EUR", "-0.05"},
		{nil, 500, "JPY", "500"},
		{nil, -500, "JPY", "-500"},
		{nil, 5, "KWD", "0.005"},
		{nil, 1000000, "HUF", "10000.00"},
		{nil, math.MinInt64, "USD", "-92233720368547758.08"},
		{nil, 500, "ISK", "500"},
		{own, 500, "ISK", "5.00"},
		{nil, 500, "MGA", "5.00"},
		{own, 500, "MGA", "500"},
		{own, 500, "USD", "5.00"},
	} {
		if got, known := test.digits.Amount(test.minor, test.code); !known || got != test.want {
			t.Errorf("%d %s with %v = %q, %v, want %s", test.minor, test.code, test.digits, got, known, test.want)
		}
	}
}

func TestAnAmountOfAnUnknownCurrencyIsNotGuessed(t *testing.T) {
	for _, code := range []string{"", "usd", "ZZZ", "BGN", "POINTS"} {
		if got, known := billing.Digits(nil).Amount(500, code); known || got != "" {
			t.Errorf("%q = %q", code, got)
		}
		properties := map[string]any{}
		if billing.Digits(nil).Set(properties, "total", 500, code); len(properties) != 0 {
			t.Errorf("%q: %v", code, properties)
		}
	}
}
