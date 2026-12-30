package usedesk

import (
	"maps"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// everyday are the names in common use that the Unicode names of the countries leave out.
var everyday = map[string]string{
	"рф": "RU", "российская федерация": "RU", "белоруссия": "BY", "республика беларусь": "BY", "республика казахстан": "KZ",
	"кыргызстан": "KG", "молдавия": "MD", "туркмения": "TM", "южная корея": "KR", "сша": "US", "usa": "US", "uae": "AE", "uk": "GB",
}

// countries are the codes of the countries by their code and their names in Russian and English, in lower case.
var countries = sync.OnceValue(func() map[string]string {
	codes := map[string]string{}
	russian, english := display.Russian.Regions(), display.English.Regions()
	for _, region := range language.Supported.Regions() {
		name := english.Name(region)
		// A withdrawn code reads as the one that replaced it, or has no name. One that is no country's
		// of its own, such as the United Nations or Ascension, has no number in the UN's list.
		if !region.IsCountry() || region.Canonicalize() != region || region.M49() == 0 || name == "" {
			continue
		}
		code := region.String()
		codes[strings.ToLower(code)], codes[strings.ToLower(name)] = code, code
		if name := russian.Name(region); name != "" {
			codes[strings.ToLower(name)] = code
		}
	}
	maps.Copy(codes, everyday)
	return codes
})

// countryOf is the ISO 3166-1 code of a country that an agent typed by hand, empty for one it does not know.
func countryOf(typed string) string {
	return countries()[strings.ToLower(strings.TrimSpace(typed))]
}
