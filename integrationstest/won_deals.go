package integrationstest

import (
	"math/big"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// DealMove is one change of a deal's stage or status.
type DealMove struct {
	At  time.Time
	Won bool
}

// DealHistory is a deal of a CRM: open when it was added, and then moved.
type DealHistory struct {
	// Moves are in order, a day after another. The service tells of the last one.
	Moves []DealMove
	// Amount is a whole number and Currency a code, each empty when nobody gave the deal one.
	Amount, Currency string
	// Nobody is a deal whose contact is gone.
	Nobody bool
}

// DealReport is how the service tells of the last move of a DealHistory.
type DealReport struct {
	// Provider asks a service that holds the deal as the history left it.
	Provider integrations.Provider
	Callback *v1.VerifyCallbackRequest
	// Resolve reads the reference that the callback gives, which the suite adds.
	Resolve *v1.ResolveNotificationRequest
}

// WonDeals holds an adapter that declares won deals to the contract of DealWon and DealLeftWon, embedded and over
// gRPC. The tests of every such adapter call it. alwaysCurrency is for a CRM that has one currency for the account,
// which no deal is without.
func WonDeals(t *testing.T, alwaysCurrency bool, crm func(t *testing.T, history DealHistory) DealReport) {
	t.Helper()
	day := func(n int) time.Time { return time.Date(2026, time.December, n, 10, 0, 0, 0, time.UTC) }
	open, won := func(n int) DealMove { return DealMove{At: day(n)} }, func(n int) DealMove { return DealMove{At: day(n), Won: true} }
	priced := func(moves ...DealMove) DealHistory { return DealHistory{Moves: moves, Amount: "1200", Currency: "EUR"} }

	// track is the one Track of a report, and whether an Identify came with it.
	track := func(t *testing.T, mode string, history DealHistory) (_ *v1.EventSourceResult, named bool) {
		t.Helper()
		report := crm(t, history)
		if !report.Provider.Manifest.GetDataSource().GetReceiveEvents().GetWonDeals() {
			t.Fatal("the manifest does not declare won deals")
		}
		registry := integrations.NewRegistry()
		if err := registry.Register(report.Provider); err != nil {
			t.Fatal(err)
		}
		var executor integrations.Executor = registry
		if mode == "remote" {
			executor = Remote(t, registry)
		}
		verified, err := executor.VerifyCallback(t.Context(), report.Callback)
		references := verified.GetBusinessEvents().GetNotificationReferences()
		if err != nil || len(references) != 1 {
			t.Fatalf("callback = %v, %v", verified, err)
		}
		request := proto.CloneOf(report.Resolve)
		request.Reference = references[0]
		resolved, err := executor.ResolveNotification(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		var found *v1.EventSourceResult
		for _, item := range resolved.GetOperations().GetItems() {
			named = named || item.GetIdentify() != nil
			if item.GetTrack() != nil {
				found = item
			}
		}
		if found == nil {
			t.Fatalf("no Event in %v", resolved)
		}
		return found, named
	}

	for _, mode := range []string{"embedded", "remote"} {
		t.Run("won deals/"+mode, func(t *testing.T) {
			first, _ := track(t, mode, priced(won(2)))
			winning := first.GetTrack().GetDealWon()
			amount, _ := new(big.Rat).SetString(winning.GetAmount())
			if winning.GetExternalId() == "" || !winning.GetWonAt().AsTime().Equal(day(2)) || winning.GetCurrency() != "EUR" ||
				amount == nil || amount.Cmp(big.NewRat(1200, 1)) != 0 {
				t.Fatalf("winning = %v", winning)
			}

			again, _ := track(t, mode, priced(won(2)))
			if !proto.Equal(again.GetTrack().GetDealWon(), winning) || again.GetMessageId() != first.GetMessageId() {
				t.Errorf("one winning reported twice: %v and %v", first, again)
			}

			left, named := track(t, mode, priced(won(2), open(3)))
			leaving := left.GetTrack().GetDealLeftWon()
			if leaving.GetExternalId() != winning.GetExternalId() || !leaving.GetLeftAt().AsTime().Equal(day(3)) || !named {
				t.Errorf("a deal that left Won = %v", left)
			}

			second, _ := track(t, mode, priced(won(2), open(3), won(4)))
			if other := second.GetTrack().GetDealWon(); other.GetExternalId() != winning.GetExternalId() ||
				!other.GetWonAt().AsTime().Equal(day(4)) || second.GetMessageId() == first.GetMessageId() {
				t.Errorf("won again = %v", second)
			}

			gone := priced(won(2), open(3))
			gone.Nobody = true
			if left, named := track(t, mode, gone); left.GetTrack().GetDealLeftWon() == nil || named {
				t.Errorf("a deal of nobody that left Won = %v", left)
			}

			if moved, _ := track(t, mode, priced(open(2))); moved.GetTrack().GetDeal() != nil {
				t.Errorf("a deal that was never won = %v", moved)
			}

			unpriced, _ := track(t, mode, DealHistory{Moves: []DealMove{won(2)}, Currency: "EUR"})
			if deal := unpriced.GetTrack().GetDealWon(); deal == nil || deal.GetAmount() != "" || deal.GetCurrency() != "EUR" {
				t.Errorf("a won deal without an amount = %v", unpriced)
			}
			if alwaysCurrency {
				return
			}
			bare, _ := track(t, mode, DealHistory{Moves: []DealMove{won(2)}, Amount: "1200"})
			if deal := bare.GetTrack().GetDealWon(); deal.GetAmount() == "" || deal.GetCurrency() != "" {
				t.Errorf("a won deal without a currency = %v", bare)
			}
		})
	}
}
