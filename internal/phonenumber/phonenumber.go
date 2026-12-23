// Package phonenumber picks the phone number of a person from those people typed into a CRM by hand.
package phonenumber

import (
	"cmp"
	"regexp"
	"strings"
)

var (
	separators    = strings.NewReplacer(" ", "", "\u00a0", "", "-", "", "(", "", ")", "", ".", "")
	international = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

// Pick is the first number typed in international format, without its separators, since it reads the
// same anywhere. With none it is the first number as typed, for the caller to read by the person's
// country or to leave out.
func Pick(typed ...string) string {
	for _, raw := range typed {
		if number := separators.Replace(raw); international.MatchString(number) {
			return number
		}
	}
	return cmp.Or(typed...)
}
