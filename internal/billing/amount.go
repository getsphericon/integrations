package billing

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/bojanz/currency"
)

// Digits are the decimal places a service counts its amounts in, by currency code in capitals, where it
// departs from ISO 4217. A service that does not depart has none.
type Digits map[string]int

// Of is how many minor units make the main one, as a power of 10. It is false for a code that ISO 4217 does
// not have, now or any more: a guess would be wrong by a factor of 10 or 100.
func (d Digits) Of(code string) (int, bool) {
	if digits, departs := d[code]; departs {
		return digits, true
	}
	digits, known := currency.GetDigits(code)
	return int(digits), known
}

// Amount is a sum in the currency's main unit, from the service's count of minor units. It is false for a
// currency that is not known.
func (d Digits) Amount(minor int64, code string) (json.Number, bool) {
	digits, known := d.Of(code)
	if !known {
		return "", false
	}
	text, negative := strings.CutPrefix(strconv.FormatInt(minor, 10), "-")
	if digits > 0 {
		text = strings.Repeat("0", max(0, digits+1-len(text))) + text
		text = text[:len(text)-digits] + "." + text[len(text)-digits:]
	}
	if negative {
		text = "-" + text
	}
	return json.Number(text), true
}

// Set gives the properties of a fact the amount under the name, or leaves it out when the currency is not
// known.
func (d Digits) Set(properties map[string]any, name string, minor int64, code string) {
	if amount, known := d.Amount(minor, code); known {
		properties[name] = amount
	}
}
