// Package phonenumber reads the numbers people type into a CRM by hand.
package phonenumber

import (
	"regexp"
	"strings"
)

var (
	separators    = strings.NewReplacer(" ", "", "\u00a0", "", "-", "", "(", "", ")", "", ".", "")
	international = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

// International is the first number typed in international format, without its separators, empty when
// none is. A caller refuses a whole customer for a number it cannot read, so an adapter leaves such a
// number out.
func International(typed ...string) string {
	for _, raw := range typed {
		if number := separators.Replace(raw); international.MatchString(number) {
			return number
		}
	}
	return ""
}
