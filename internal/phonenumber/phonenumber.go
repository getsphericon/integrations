// Package phonenumber picks the phone number of a person from those people typed into a CRM by hand.
package phonenumber

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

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
	if !plain(typed) {
		return ""
	}
	if strings.Contains(typed, "+") {
		return international(typed)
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
	if !plain(typed) {
		return ""
	}
	// With no default country, only a number with a plus parses.
	return e164(phonenumbers.Parse(typed, ""))
}

// plain says whether nothing but one number was typed: digits, a plus, spaces, dashes, brackets and dots. The
// library reads letters as the keys of a phone and joins what stands after a slash, so a name, an extension or
// a second number would make it the number of someone else.
func plain(typed string) bool {
	return !strings.ContainsFunc(typed, func(r rune) bool {
		return r != '+' && r != '.' && !unicode.In(r, unicode.Nd, unicode.Zs, unicode.Pd, unicode.Ps, unicode.Pe)
	})
}

// e164 is empty for a number that cannot exist.
func e164(number *phonenumbers.PhoneNumber, err error) string {
	if err != nil || !phonenumbers.IsValidNumber(number) {
		return ""
	}
	return phonenumbers.Format(number, phonenumbers.E164)
}
