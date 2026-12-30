package integrationstest

import (
	"math/big"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// DealMove is one change of a deal's stage or status.
type DealMove struct {
	At  time.Time
	Won bool
	// Elsewhere is a stage of another pipeline than the one the deal was added to.
	Elsewhere bool
}

// DealCRM is what the CRM cannot hold.
type DealCRM struct {
	// OneCurrency is a CRM with one currency for the account, which no deal is without.
	OneCurrency bool
	// WholeAmounts is a CRM whose amounts have no fraction.
	WholeAmounts bool
}

// DealHistory is a deal of a CRM: open when it was added, and then moved.
type DealHistory struct {
	// Moves are in order. The service tells of the last one.
	Moves []DealMove
	// Later are the moves after that one, made before the adapter reads the deal.
	Later []DealMove
	// Edited makes the service tell of an edit an hour after the last move instead, which changed no stage or status.
	Edited bool
	// Amount is a decimal and Currency a code, each empty when nobody gave the deal one.
	Amount, Currency string
	// Nobody is a deal whose contact is gone.
	Nobody bool
}

// DealReport is how the service tells of a DealHistory.
type DealReport struct {
	// Provider asks a service that holds the deal as the history left it.
	Provider integrations.Provider
	Callback *v1.VerifyCallbackRequest
	// Resolve reads the reference that the callback gives, which the suite adds.
	Resolve *v1.ResolveNotificationRequest
}

// WonDeals holds an adapter that declares won deals to the contract of DealWon and DealLeftWon, embedded and over
// gRPC. The tests of every such adapter call it.
func WonDeals(t *testing.T, limits DealCRM, crm func(t *testing.T, history DealHistory) DealReport) {
	t.Helper()
	day := func(n int) time.Time { return time.Date(2026, time.December, n, 10, 0, 0, 0, time.UTC) }
	open, won := func(n int) DealMove { return DealMove{At: day(n)} }, func(n int) DealMove { return DealMove{At: day(n), Won: true} }
	// A float does not hold it.
	price := "12345678901234567.89"
	if limits.WholeAmounts {
		price = "1200"
	}
	priced := func(moves ...DealMove) DealHistory { return DealHistory{Moves: moves, Amount: price, Currency: "EUR"} }

	// told is the one Track of a report, nil when it has none, and whether an Identify came with it.
	told := func(t *testing.T, mode string, history DealHistory) (found *v1.EventSourceResult, named bool) {
		t.Helper()
		report := crm(t, history)
		if !report.Provider.Manifest.GetDataSource().GetReceiveEvents().GetWonDeals() {
			t.Fatal("the manifest does not declare won deals")
		}
		registry := executor.NewRegistry()
		if err := registry.Register(report.Provider); err != nil {
			t.Fatal(err)
		}
		var executor integrations.Executor = registry
		if mode == "remote" {
			executor = Remote(t, registry)
		}
		verified, err := executor.VerifyCallback(t.Context(), report.Callback)
		references := verified.GetBusinessEvents().GetNotificationReferences()
		if err == nil && len(references) == 0 && verified.GetOutcome() == v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED {
			return nil, false
		}
		if err != nil || len(references) != 1 {
			t.Fatalf("callback = %v, %v", verified, err)
		}
		request := proto.CloneOf(report.Resolve)
		request.Reference = references[0]
		resolved, err := executor.ResolveNotification(t.Context(), request)
		if err != nil || resolved.GetIssue() != nil {
			t.Fatalf("resolved = %v, %v", resolved, err)
		}
		for _, item := range resolved.GetOperations().GetItems() {
			named = named || item.GetIdentify() != nil
			if item.GetTrack() != nil {
				found = item
			}
		}
		return found, named
	}
	// track is told of a report that has to have a Track.
	track := func(t *testing.T, mode string, history DealHistory) (*v1.EventSourceResult, bool) {
		t.Helper()
		found, named := told(t, mode, history)
		if found == nil {
			t.Fatalf("no Event of %+v", history)
		}
		return found, named
	}
	// same tells whether two reports are of one winning.
	same := func(a, b *v1.EventSourceResult) bool {
		one, other := a.GetTrack().GetDealWon(), b.GetTrack().GetDealWon()
		return one != nil && other != nil && one.GetExternalId() == other.GetExternalId() && one.GetWonAt().AsTime().Equal(other.GetWonAt().AsTime()) &&
			a.GetMessageId() == b.GetMessageId()
	}

	for _, mode := range []string{"embedded", "remote"} {
		t.Run("won deals/"+mode, func(t *testing.T) {
			first, _ := track(t, mode, priced(won(2)))
			winning := first.GetTrack().GetDealWon()
			amount, _ := new(big.Rat).SetString(winning.GetAmount())
			want, _ := new(big.Rat).SetString(price)
			if winning.GetExternalId() == "" || !winning.GetWonAt().AsTime().Equal(day(2)) || winning.GetCurrency() != "EUR" ||
				amount == nil || amount.Cmp(want) != 0 {
				t.Fatalf("winning = %v", winning)
			}

			again, _ := track(t, mode, priced(won(2)))
			if !proto.Equal(again.GetTrack().GetDealWon(), winning) || again.GetMessageId() != first.GetMessageId() {
				t.Errorf("one winning reported twice: %v and %v", first, again)
			}

			// Won in one pipeline and then moved to the won stage of another, soon or late.
			for _, after := range []time.Duration{5 * time.Second, time.Hour} {
				move := DealMove{At: day(2).Add(after), Won: true, Elsewhere: true}
				before := priced(won(2))
				before.Later = []DealMove{move}
				if read, _ := track(t, mode, before); !same(read, first) {
					t.Errorf("a winning read after a move to another pipeline %v later = %v, want that of %v", after, read, first)
				}
				if moved, _ := told(t, mode, priced(won(2), move)); moved.GetTrack().GetDeal() != nil && !same(moved, first) {
					t.Errorf("a move to another pipeline %v after the winning = %v", after, moved)
				}
			}

			edited := priced(won(2))
			edited.Edited, edited.Amount = true, "1300"
			if edit, _ := told(t, mode, edited); edit.GetTrack().GetDeal() != nil && !same(edit, first) {
				t.Errorf("a later edit of a won deal = %v", edit)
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
			if limits.OneCurrency {
				return
			}
			bare, _ := track(t, mode, DealHistory{Moves: []DealMove{won(2)}, Amount: "1200"})
			if deal := bare.GetTrack().GetDealWon(); deal.GetAmount() == "" || deal.GetCurrency() != "" {
				t.Errorf("a won deal without a currency = %v", bare)
			}
		})
	}
}
