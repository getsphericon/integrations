package usedesk

import (
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// everyday are the names in common use that the Unicode names of the countries leave out.
var everyday = map[string]string{
	"рф": "RU", "российская федерация": "RU", "белоруссия": "BY", "республика беларусь": "BY", "республика казахстан": "KZ",
	"кыргызстан": "KG", "молдавия": "MD", "туркмения": "TM", "южная корея": "KR", "сша": "US", "оаэ": "AE", "usa": "US", "uae": "AE", "uk": "GB",
}

// countries are the codes of the countries by their code and their names in Russian and English, in lower case.
var countries = sync.OnceValue(func() map[string]string {
	codes := make(map[string]string, 1024)
	names := []display.Namer{display.Russian.Regions(), display.English.Regions()}
	for first := 'A'; first <= 'Z'; first++ {
		for second := 'A'; second <= 'Z'; second++ {
			code := string([]rune{first, second})
			region, err := language.ParseRegion(code)
			// A withdrawn code reads as the one that replaced it, or has no name. One that is no country's
			// of its own, such as the United Nations or Ascension, has no number in the UN's list.
			if err != nil || !region.IsCountry() || region.Canonicalize().String() != code ||
				region.M49() == 0 || display.English.Regions().Name(region) == "" {
				continue
			}
			codes[strings.ToLower(code)] = code
			for _, namer := range names {
				if name := namer.Name(region); name != "" {
					codes[strings.ToLower(name)] = code
				}
			}
		}
	}
	for name, code := range everyday {
		codes[name] = code
	}
	return codes
})

// countryOf is the ISO 3166-1 code of a country that an agent typed by hand, empty for one it does not know.
func countryOf(typed string) string {
	return countries()[strings.ToLower(strings.TrimSpace(typed))]
}
