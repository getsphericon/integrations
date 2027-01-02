package integrationstest

import (
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/samber/lo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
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
	// Moves are in order. The service tells of the last one; a read of an Import stream sees them all.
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

// DealReport is how the service tells of a DealHistory: by a callback, or by the Import stream that Read asks.
type DealReport struct {
	// Provider asks a service that holds the deal as the history left it.
	Provider integrations.Provider
	Callback *v1.VerifyCallbackRequest
	// Resolve reads the reference that the callback gives, which the suite adds.
	Resolve *v1.ResolveNotificationRequest
	// Read is the first page of a read of the Events that holds the whole history, in place of Callback and Resolve.
	// The suite follows its checkpoints to the end. The Event of a move occurred at the time of the move, and every
	// winning and leaving of the history has one. The moves span pages: a page holds the Tracks of one move at most, so
	// the adapter's fake, or a bound that its test lowers, makes the read split between them. A read with several moves
	// in one page fails.
	Read *v1.ReadImportPageRequest
}

// WonDeals holds an adapter that declares won deals to the contract of DealWon and DealLeftWon, embedded and over
// gRPC. The tests of every such adapter call it. An adapter that tells of deals both ways calls it for each.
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

	// firstWinning is the message_id of the winning at day 2, which every read of it repeats.
	firstWinning := ""
	// told is the one Track of a report, nil when it has none, and whether an Identify came with it.
	told := func(t *testing.T, mode string, history DealHistory) (found *v1.EventSourceResult, named bool) {
		t.Helper()
		report := crm(t, history)
		if !report.Provider.Manifest.GetDataSource().GetWonDeals() {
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
		var items []*v1.EventSourceResult
		if report.Read != nil {
			items = readEvents(t, executor, report.Read)
			if again := readEvents(t, executor, report.Read); !slices.EqualFunc(items, again, func(a, b *v1.EventSourceResult) bool {
				return a.GetMessageId() == b.GetMessageId()
			}) {
				t.Errorf("a second read gives other message ids: %v and %v", items, again)
			}
		} else {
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
			items = resolved.GetOperations().GetItems()
		}
		winnings, leavings := turns(history)
		// A read sees every move, so the Event of the last one is found by its time.
		last := history.Moves[len(history.Moves)-1].At
		ids := map[string]bool{}
		for _, item := range items {
			track := item.GetTrack()
			if track == nil {
				continue
			}
			if won := track.GetDealWon(); won != nil && !slices.ContainsFunc(winnings, won.GetWonAt().AsTime().Equal) {
				t.Errorf("a winning at %v, when the deal was not won: %v", won.GetWonAt().AsTime(), item)
			}
			if left := track.GetDealLeftWon(); left != nil && !slices.ContainsFunc(leavings, left.GetLeftAt().AsTime().Equal) {
				t.Errorf("a leaving at %v, when the deal did not leave Won: %v", left.GetLeftAt().AsTime(), item)
			}
			if ids[item.GetMessageId()] {
				t.Errorf("two Events have the message id %q", item.GetMessageId())
			}
			ids[item.GetMessageId()] = true
			if report.Read != nil && !item.GetOccurredAt().AsTime().Equal(last) {
				continue
			}
			if found != nil {
				t.Fatalf("two Events of one move: %v and %v", found, item)
			}
			found = item
		}
		for _, item := range items {
			named = named || (item.GetIdentify() != nil && item.GetMessageId() == found.GetMessageId())
		}
		if report.Read != nil {
			// A winning about nobody is no Event; a leaving is one all the same.
			if !history.Nobody {
				everyTurn(t, "winning", winnings, items, func(track *v1.EventSourceTrack) *timestamppb.Timestamp { return track.GetDealWon().GetWonAt() })
			}
			everyTurn(t, "leaving", leavings, items, func(track *v1.EventSourceTrack) *timestamppb.Timestamp { return track.GetDealLeftWon().GetLeftAt() })
			for _, item := range items {
				won := item.GetTrack().GetDealWon()
				if won != nil && firstWinning != "" && won.GetWonAt().AsTime().Equal(day(2)) && item.GetMessageId() != firstWinning {
					t.Errorf("the winning at %v has the message id %q, and had %q", day(2), item.GetMessageId(), firstWinning)
				}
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
			firstWinning = first.GetMessageId()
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

// everyTurn holds a read to one Event of each turn, which occurred at its time.
func everyTurn(t *testing.T, kind string, turns []time.Time, items []*v1.EventSourceResult, of func(*v1.EventSourceTrack) *timestamppb.Timestamp) {
	t.Helper()
	for _, turn := range turns {
		told := lo.Filter(items, func(item *v1.EventSourceResult, _ int) bool {
			at := of(item.GetTrack())
			return at != nil && at.AsTime().Equal(turn)
		})
		if len(told) != 1 || !told[0].GetOccurredAt().AsTime().Equal(turn) {
			t.Errorf("the %s at %v is told by %v", kind, turn, told)
		}
	}
}

// readEvents are the operations of every page of a read.
func readEvents(t *testing.T, executor integrations.Executor, first *v1.ReadImportPageRequest) []*v1.EventSourceResult {
	t.Helper()
	request := proto.CloneOf(first)
	var items []*v1.EventSourceResult
	for range 100 {
		page, err := executor.ReadImportPage(t.Context(), request)
		if err != nil || page.GetIssue() != nil {
			t.Fatalf("page = %v, %v", page, err)
		}
		var moves []time.Time
		for _, operation := range page.GetOperations() {
			event := operation.GetEvent()
			if event == nil {
				continue
			}
			items = append(items, event)
			if at := event.GetOccurredAt().AsTime(); event.GetTrack() != nil && !slices.ContainsFunc(moves, at.Equal) {
				moves = append(moves, at)
			}
		}
		if len(moves) > 1 {
			t.Fatalf("one page tells of the moves at %v, and the moves must span pages", moves)
		}
		if page.GetComplete() {
			return items
		}
		request.Checkpoint = page.GetCheckpoint()
	}
	t.Fatal("the read does not end")
	return nil
}

// turns are when the deal of the history was won, and when it left Won.
func turns(history DealHistory) (winnings, leavings []time.Time) {
	won := false
	for _, move := range slices.Concat(history.Moves, history.Later) {
		switch {
		case move.Won && !won:
			winnings = append(winnings, move.At)
		case !move.Won && won:
			leavings = append(leavings, move.At)
		}
		won = move.Won
	}
	return winnings, leavings
}
