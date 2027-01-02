package magento

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/samber/lo"
)

// The filter that keeps a row. Every value must be of letters, digits, hyphens, periods, underscores
// and tildes: Magento encodes a bracketed parameter's value once more than OAuth 1.0a
// says before it signs, so a value that encoding changes would break the signature.
type filter struct{ field, condition, value string }

// criteria is a search of Magento's lists: the rows that pass a filter of every group, by ascending
// entity id.
type criteria struct {
	groups     [][]filter
	size, page int
}

func (c criteria) values() url.Values {
	values := url.Values{
		"searchCriteria[pageSize]":                 {strconv.Itoa(c.size)},
		"searchCriteria[currentPage]":              {strconv.Itoa(max(c.page, 1))},
		"searchCriteria[sortOrders][0][field]":     {"entity_id"},
		"searchCriteria[sortOrders][0][direction]": {"ASC"},
	}
	for group, filters := range c.groups {
		for i, f := range filters {
			prefix := "searchCriteria[filterGroups][" + strconv.Itoa(group) + "][filters][" + strconv.Itoa(i) + "]"
			values.Set(prefix+"[field]", f.field)
			values.Set(prefix+"[conditionType]", f.condition)
			values.Set(prefix+"[value]", f.value)
		}
	}
	return values
}

func newNonce() string { return rand.Text() }

// authorization is the OAuth 1.0a header of a request, signed with HMAC-SHA256, the one method
// Magento takes. An integration's token as a Bearer token is off by default since 2.4.4.
func (s store) authorization(method, address string, query url.Values, nonce, timestamp string) string {
	protocol := map[string]string{
		"oauth_consumer_key": s.consumerKey, "oauth_token": s.token, "oauth_signature_method": "HMAC-SHA256",
		"oauth_timestamp": timestamp, "oauth_nonce": nonce, "oauth_version": "1.0",
	}
	pairs := lo.MapToSlice(protocol, func(name, value string) [2]string { return [2]string{percent(name), percent(value)} })
	for name, values := range query {
		for _, value := range values {
			pairs = append(pairs, [2]string{percent(name), percent(value)})
		}
	}
	slices.SortFunc(pairs, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	joined := lo.Map(pairs, func(pair [2]string, _ int) string { return pair[0] + "=" + pair[1] })
	base := method + "&" + percent(address) + "&" + percent(strings.Join(joined, "&"))
	mac := hmac.New(sha256.New, []byte(percent(s.consumerSecret)+"&"+percent(s.tokenSecret)))
	_, _ = mac.Write([]byte(base))
	protocol["oauth_signature"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	header := lo.MapToSlice(protocol, func(name, value string) string { return name + `="` + percent(value) + `"` })
	slices.Sort(header)
	return "OAuth " + strings.Join(header, ", ")
}

// percent is the encoding of RFC 3986, which OAuth signs.
func percent(value string) string { return strings.ReplaceAll(url.QueryEscape(value), "+", "%20") }
