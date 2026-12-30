package executor_test

import (
	"testing"

	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestWhatATrackSaysOfADealIsChecked(t *testing.T) {
	at := &timestamppb.Timestamp{Seconds: 1000}
	won := func(change func(*v1.DealWon)) *v1.EventSourceTrack {
		deal := &v1.DealWon{ExternalId: "12", WonAt: at, Amount: "0.50", Currency: "EUR"}
		change(deal)
		return &v1.EventSourceTrack{Action: "Deal Won", Deal: &v1.EventSourceTrack_DealWon{DealWon: deal}}
	}
	left := func(deal *v1.DealLeftWon) *v1.EventSourceTrack {
		return &v1.EventSourceTrack{Action: "Deal Lost", Deal: &v1.EventSourceTrack_DealLeftWon{DealLeftWon: deal}}
	}
	for name, test := range map[string]struct {
		track   *v1.EventSourceTrack
		refused bool
	}{
		"no deal":             {&v1.EventSourceTrack{Action: "Seen"}, false},
		"won":                 {won(func(*v1.DealWon) {}), false},
		"no amount":           {won(func(d *v1.DealWon) { d.Amount = "" }), false},
		"no currency":         {won(func(d *v1.DealWon) { d.Currency = "" }), false},
		"no id":               {won(func(d *v1.DealWon) { d.ExternalId = "" }), true},
		"no time":             {won(func(d *v1.DealWon) { d.WonAt = nil }), true},
		"nothing paid":        {won(func(d *v1.DealWon) { d.Amount = "0.00" }), true},
		"a negative amount":   {won(func(d *v1.DealWon) { d.Amount = "-1" }), true},
		"an exponent":         {won(func(d *v1.DealWon) { d.Amount = "1e3" }), true},
		"a currency in words": {won(func(d *v1.DealWon) { d.Currency = "euro" }), true},
		"left":                {left(&v1.DealLeftWon{ExternalId: "12", LeftAt: at}), false},
		"left with no id":     {left(&v1.DealLeftWon{LeftAt: at}), true},
		"left with no time":   {left(&v1.DealLeftWon{ExternalId: "12"}), true},
	} {
		result := &v1.EventSourceResult{OccurredAt: at, Operation: &v1.EventSourceResult_Track{Track: test.track}}
		provider := contractProvider{
			manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT),
			callback: &v1.VerifyCallbackResponse{Result: &v1.VerifyCallbackResponse_BusinessEvents{
				BusinessEvents: &v1.BusinessEvents{Operations: []*v1.EventSourceResult{result}},
			}},
			page: &v1.ReadImportPageResponse{Operations: []*v1.ImportOperation{{Effect: &v1.ImportOperation_Event{Event: result}}}},
			resolved: &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
				Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{result}},
			}},
		}
		for mode, executor := range contractExecutors(t, provider) {
			_, callbackErr := executor.VerifyCallback(t.Context(), contractCallback())
			_, pageErr := executor.ReadImportPage(t.Context(), contractRead())
			_, resolveErr := executor.ResolveNotification(t.Context(), contractResolve(nil))
			for operation, err := range map[string]error{"callback": callbackErr, "import": pageErr, "resolve": resolveErr} {
				if (err != nil) != test.refused {
					t.Errorf("%s, %s %s: %v", name, mode, operation, err)
				}
			}
		}
	}
}

func TestWonDealsNeedAnAccount(t *testing.T) {
	manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED)
	manifest.DataSource.ReceiveEvents.WonDeals = true
	if err := executor.NewRegistry().Register(contractProvider{manifest: manifest}.provider()); err == nil {
		t.Error("a forwarded source declared won deals")
	}
}
