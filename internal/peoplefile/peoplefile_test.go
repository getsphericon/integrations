package peoplefile_test

import (
	"errors"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/peoplefile"
)

func TestAListIsReadNoFurtherThanItsLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		limits peoplefile.Limits
		read   int
		err    error
	}{
		"room for all":    {peoplefile.Limits{People: 10, Bytes: 1000}, 10, nil},
		"too many people": {peoplefile.Limits{People: 3, Bytes: 1000}, 4, peoplefile.ErrTooLong},
		"too long a file": {peoplefile.Limits{People: 10, Bytes: 40}, 3, peoplefile.ErrTooLong},
	} {
		read := 0
		file, err := peoplefile.Read(func(yield func(*v1.AdAudienceMember, error) bool) {
			for range 10 {
				read++
				if !yield(&v1.AdAudienceMember{Email: "ann@example.com"}, nil) {
					return
				}
			}
		}, "email,phone", func([]byte) string { return "0123456789" }, tc.limits)
		if !errors.Is(err, tc.err) || read != tc.read || err == nil && file.People() != 10 {
			t.Errorf("%s: read %d people, %v", name, read, err)
		}
	}
}
