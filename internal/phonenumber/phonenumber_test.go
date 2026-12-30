package phonenumber_test

import (
	"testing"

	"github.com/getsphericon/integrations/internal/phonenumber"
)

func TestPick(t *testing.T) {
	for name, tc := range map[string]struct {
		typed []string
		want  string
	}{
		"a plus and separators":       {[]string{"+7 (925) 469-74-03"}, "+79254697403"},
		"another country":             {[]string{"+44 20 7946 0958"}, "+442079460958"},
		"the first with a plus":       {[]string{"020 7946 0958", "+44 20 7946 0958", "+1 650-555-0123"}, "+442079460958"},
		"no plus":                     {[]string{"", "79254697403", "8 (925) 469-74-03"}, "79254697403"},
		"an extension":                {[]string{"+7 925 469-74-03 ext. 12"}, "+7 925 469-74-03 ext. 12"},
		"after one with an extension": {[]string{"+7 925 469-74-03 доб. 12", "+1 650-555-0123"}, "+16505550123"},
		"a number that cannot exist":  {[]string{"+1 (555) 555-0100"}, "+1 (555) 555-0100"},
		"a name":                      {[]string{"+49 30 123456 Max"}, "+49 30 123456 Max"},
		"a short extension":           {[]string{"+49 30 123456 p. 2"}, "+49 30 123456 p. 2"},
		"an extension after a sign":   {[]string{"+49 30 123456*12", "+49 30 123456#12"}, "+49 30 123456*12"},
		"a second number":             {[]string{"+49 30 123456/57", "+49 30 123456 ~ 57"}, "+49 30 123456/57"},
		"a second plus":               {[]string{"+49 30 123456 +49 30 123457"}, "+49 30 123456 +49 30 123457"},
		"spaces that do not break":    {[]string{"+49\u00a030\u00a0123456"}, "+4930123456"},
		"no number":                   {[]string{"ext. 12"}, "ext. 12"},
		"nothing":                     {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := phonenumber.Pick(tc.typed...); got != tc.want {
				t.Errorf("Pick(%q) = %q, want %q", tc.typed, got, tc.want)
			}
		})
	}
}

func TestPickRegional(t *testing.T) {
	for name, tc := range map[string]struct {
		typed []string
		want  string
	}{
		"a plus":                             {[]string{"+44 20 7946 0958"}, "+442079460958"},
		"Russia":                             {[]string{"79254697403"}, "+79254697403"},
		"Russia with its trunk prefix":       {[]string{"8 (925) 469-74-03"}, "+79254697403"},
		"Kazakhstan with its trunk prefix":   {[]string{"87011234567"}, "+77011234567"},
		"eleven digits that read as Russian": {[]string{"84912345678"}, "+74912345678"},
		"Armenia":                            {[]string{"37477123456"}, "+37477123456"},
		"Azerbaijan":                         {[]string{"994501234567"}, "+994501234567"},
		"Belarus":                            {[]string{"375 29 123-45-67"}, "+375291234567"},
		"Georgia":                            {[]string{"995555123456"}, "+995555123456"},
		"Kyrgyzstan":                         {[]string{"996700123456"}, "+996700123456"},
		"Moldova":                            {[]string{"37360123456"}, "+37360123456"},
		"Tajikistan":                         {[]string{"992917123456"}, "+992917123456"},
		"Turkmenistan":                       {[]string{"99366123456"}, "+99366123456"},
		"Ukraine":                            {[]string{"380501234567"}, "+380501234567"},
		"Uzbekistan":                         {[]string{"998901234567"}, "+998901234567"},
		"Belarus with its trunk prefix":      {[]string{"80291234567"}, "80291234567"},
		"the same with separators":           {[]string{"8 029 123-45-67"}, "8 029 123-45-67"},
		"ten digits of Russia":               {[]string{"9254697403"}, "9254697403"},
		"ten digits of the United States":    {[]string{"4155550100"}, "4155550100"},
		"another country without its plus":   {[]string{"442079460958"}, "442079460958"},
		"a plus on a number refused":         {[]string{"+8 925 469-74-03"}, "+8 925 469-74-03"},
		"an extension":                       {[]string{"+7 925 469-74-03 ext. 12"}, "+7 925 469-74-03 ext. 12"},
		"an extension without a plus":        {[]string{"8 925 469-74-03 доб. 12"}, "8 925 469-74-03 доб. 12"},
		"an extension in eleven digits":      {[]string{"8 (495) 123-45 ext 6"}, "8 (495) 123-45 ext 6"},
		"an extension of a neighbour":        {[]string{"375 29 123-45-67 ext. 12"}, "375 29 123-45-67 ext. 12"},
		"a word after a neighbour's number":  {[]string{"375 800 123 mob"}, "375 800 123 mob"},
		"two numbers in one":                 {[]string{"8 925 469-74-03, 8 925 469-74-04"}, "8 925 469-74-03, 8 925 469-74-04"},
		"the first known":                    {[]string{"9254697403", "8 (925) 469-74-03", "+1 650-555-0123"}, "+79254697403"},
		"none known":                         {[]string{"", "555-0100", "4155550100"}, "555-0100"},
		"nothing":                            {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := phonenumber.PickRegional(tc.typed...); got != tc.want {
				t.Errorf("PickRegional(%q) = %q, want %q", tc.typed, got, tc.want)
			}
		})
	}
}
