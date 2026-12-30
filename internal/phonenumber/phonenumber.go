// Package phonenumber picks the phone number of a person from those people typed into a CRM by hand.
package phonenumber

import (
	"cmp"
	"slices"
	"strings"

	"github.com/nyaruka/phonenumbers/v2"
)

// neighbours are the countries around Russia and Kazakhstan whose numbers are read without their plus. The
// digits of any other country could be a national number.
var neighbours = []string{"AM", "AZ", "BY", "GE", "KG", "MD", "TJ", "TM", "UA", "UZ"}

// Pick is the first number typed with a plus, in E.164, since it reads the same anywhere. With none it is the
// first number as typed, for the caller to read by the person's country or to leave out.
func Pick(typed ...string) string {
	return pick(international, typed)
}

// PickRegional is Pick for a service whose numbers are mostly of Russia and the countries around it: it takes
// the first number ReadRegional knows.
func PickRegional(typed ...string) string {
	return pick(ReadRegional, typed)
}

// ReadRegional is the number in E.164, or empty when its country is not known. Without a plus, eleven digits
// that begin with 7 or 8 are read as typed in Russia, which covers Kazakhstan, and other digits only as the
// number of a neighbour with its country code. Ten digits are never read as Russian: a number of the United
// States has as many.
func ReadRegional(typed string) string {
	if number := international(typed); number != "" || strings.Contains(typed, "+") {
		return number
	}
	if digits := phonenumbers.NormalizeDigitsOnly(typed); len(digits) == 11 && (digits[0] == '7' || digits[0] == '8') {
		return e164(phonenumbers.Parse(typed, "RU"))
	}
	number, err := phonenumbers.Parse("+"+typed, "")
	if err != nil || !slices.Contains(neighbours, phonenumbers.GetRegionCodeForNumber(number)) {
		return ""
	}
	return e164(number, nil)
}

func pick(read func(string) string, typed []string) string {
	for _, raw := range typed {
		if number := read(raw); number != "" {
			return number
		}
	}
	return cmp.Or(typed...)
}

// international is a number typed with a plus, in E.164.
func international(typed string) string {
	// With no default country, only a number with a plus parses.
	return e164(phonenumbers.Parse(typed, ""))
}

// e164 is empty for a number that cannot exist, and for one with an extension, which E.164 would drop.
func e164(number *phonenumbers.PhoneNumber, err error) string {
	if err != nil || !phonenumbers.IsValidNumber(number) || number.GetExtension() != "" {
		return ""
	}
	return phonenumbers.Format(number, phonenumbers.E164)
}
