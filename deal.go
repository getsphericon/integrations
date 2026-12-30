package integrations

import (
	"regexp"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// validDeal tells whether what a Track says of a deal names the deal and the time, and gives no amount or
// currency that is not one. Either may be missing.
func validDeal(track *v1.EventSourceTrack) bool {
	switch deal := track.GetDeal().(type) {
	case *v1.EventSourceTrack_DealWon:
		won := deal.DealWon
		return won.GetExternalId() != "" && won.GetWonAt().CheckValid() == nil &&
			(won.GetAmount() == "" || positiveDecimal(won.GetAmount())) &&
			(won.GetCurrency() == "" || currencyCode.MatchString(won.GetCurrency()))
	case *v1.EventSourceTrack_DealLeftWon:
		return deal.DealLeftWon.GetExternalId() != "" && deal.DealLeftWon.GetLeftAt().CheckValid() == nil
	default:
		return true
	}
}
