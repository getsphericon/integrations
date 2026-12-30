package executor_test

import (
	"testing"

	"github.com/getsphericon/integrations"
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
		manifest := contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)
		manifest.DataSource.WonDeals = true
		provider := contractProvider{
			manifest: manifest,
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

// A caller takes what a Track says of a deal from a Provider that declares won deals alone, however it tells.
func TestADealOfAnUndeclaredProviderIsRefused(t *testing.T) {
	at := &timestamppb.Timestamp{Seconds: 1000}
	result := &v1.EventSourceResult{OccurredAt: at, Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
		Action: "Deal Lost", Deal: &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: "12", LeftAt: at}},
	}}}
	direct := contractProvider{
		manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT),
		callback: &v1.VerifyCallbackResponse{Result: &v1.VerifyCallbackResponse_BusinessEvents{
			BusinessEvents: &v1.BusinessEvents{Operations: []*v1.EventSourceResult{result}},
		}},
		page: &v1.ReadImportPageResponse{Operations: []*v1.ImportOperation{{Effect: &v1.ImportOperation_Event{Event: result}}}},
		resolved: &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
			Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{result}},
		}},
	}
	forwarded := contractProvider{
		manifest:  contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED),
		forwarded: &v1.NormalizeEventSourceResponse{Results: []*v1.EventSourceResult{result}},
	}
	for mode, executor := range contractExecutors(t, direct) {
		// A client of a server that checks nothing has no manifest to hold the answer to.
		if mode == "unchecked server" {
			continue
		}
		_, callbackErr := executor.VerifyCallback(t.Context(), contractCallback())
		_, pageErr := executor.ReadImportPage(t.Context(), contractRead())
		_, resolveErr := executor.ResolveNotification(t.Context(), contractResolve(nil))
		for operation, err := range map[string]error{"callback": callbackErr, "import": pageErr, "resolve": resolveErr} {
			if err == nil {
				t.Errorf("%s %s passed a deal", mode, operation)
			}
		}
	}
	for mode, executor := range contractExecutors(t, forwarded) {
		if mode == "unchecked server" {
			continue
		}
		_, err := executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
			ProviderId: "contract", SettingsVersion: 1, Body: []byte(`{}`),
		})
		if err == nil {
			t.Errorf("%s forwarded passed a deal", mode)
		}
	}
}

// A Provider that declares won deals has an account and a way to tell of a deal.
func TestWhoMayDeclareWonDeals(t *testing.T) {
	direct, forwarded := v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT, v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED
	stream := func(reader v1.ImportReader) []*v1.ImportStream {
		return []*v1.ImportStream{{Id: "deals", DisplayName: "Deals", SyncModes: []string{"all"}, Reader: reader}}
	}
	events := stream(v1.ImportReader_IMPORT_READER_EVENTS)
	for name, test := range map[string]struct {
		mode      v1.EventReceptionMode
		streams   []*v1.ImportStream
		noAccount bool
		refused   bool
	}{
		"a direct reception":               {mode: direct},
		"a stream of Events":               {streams: events},
		"a forwarded source with a stream": {mode: forwarded, streams: events},
		"neither":                          {refused: true},
		"a forwarded source":               {mode: forwarded, refused: true},
		"a stream of people":               {streams: stream(v1.ImportReader_IMPORT_READER_CUSTOMERS), refused: true},
		"a stream without an account":      {streams: events, noAccount: true, refused: true},
		"a reception without an account":   {mode: direct, noAccount: true, refused: true},
	} {
		manifest := contractManifest(direct)
		manifest.DataSource = &v1.DataSourceDefinition{WonDeals: true, ImportStreams: test.streams}
		if test.mode != v1.EventReceptionMode_EVENT_RECEPTION_MODE_UNSPECIFIED {
			manifest.DataSource.ReceiveEvents = &v1.EventReception{Mode: test.mode}
		}
		if test.noAccount {
			manifest.AccountSchemaJson = ""
		}
		adapter := contractProvider{manifest: manifest}
		provider := integrations.Provider{Manifest: manifest, Connection: adapter}
		switch test.mode {
		case direct:
			provider.Callbacks = adapter
		case forwarded:
			provider.EventSource = adapter
		case v1.EventReceptionMode_EVENT_RECEPTION_MODE_UNSPECIFIED:
		}
		if len(test.streams) != 0 {
			provider.ImportStreams = adapter
		}
		err := executor.NewRegistry().Register(provider)
		if (err != nil) != test.refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}
