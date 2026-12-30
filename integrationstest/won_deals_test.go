package integrationstest_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// readCRM tells of a deal by an Import stream alone, one move on each page.
type readCRM struct {
	history integrationstest.DealHistory
}

func (readCRM) CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return &v1.CheckConnectionResponse{}, nil
}

func (c readCRM) ReadImportPage(_ context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	moves := append(append([]integrationstest.DealMove{}, c.history.Moves...), c.history.Later...)
	n, _ := strconv.Atoi(string(req.GetCheckpoint()))
	move, won := moves[n], false
	var wonAt time.Time
	for _, before := range moves[:n+1] {
		if before.Won && !won {
			wonAt = before.At
		}
		won = before.Won
	}
	track := &v1.EventSourceTrack{Action: "Deal Stage Changed"}
	switch {
	case move.Won && wonAt.Equal(move.At):
		track.Deal = &v1.EventSourceTrack_DealWon{DealWon: &v1.DealWon{
			ExternalId: "1", WonAt: timestamppb.New(move.At), Amount: c.history.Amount, Currency: c.history.Currency,
		}}
	case !move.Won && n > 0 && moves[n-1].Won:
		track.Deal = &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: "1", LeftAt: timestamppb.New(move.At)}}
	}
	message, at := "1:"+move.At.Format(time.RFC3339Nano), timestamppb.New(move.At)
	var operations []*v1.ImportOperation
	add := func(result *v1.EventSourceResult) {
		result.MessageId, result.OccurredAt = message, at
		operations = append(operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: result}})
	}
	if !c.history.Nobody {
		add(&v1.EventSourceResult{
			Call:      v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: []byte(`{"email":"ada@example.com"}`)}},
		})
	}
	add(&v1.EventSourceResult{Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, Operation: &v1.EventSourceResult_Track{Track: track}})
	complete := n == len(moves)-1
	checkpoint := []byte(strconv.Itoa(n + 1))
	if complete {
		checkpoint = nil
	}
	return &v1.ReadImportPageResponse{Operations: operations, Checkpoint: checkpoint, Complete: complete}, nil
}

// The suite holds an adapter that only reads to the histories of one that is called.
func TestWonDealsOfAnImportStream(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		crm := readCRM{history}
		return integrationstest.DealReport{
			Provider: integrations.Provider{
				Manifest: &v1.ProviderManifest{
					ProviderId: "read-crm", DisplayName: "Read CRM", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
					AccountSchemaJson: `{}`,
					DataSource: &v1.DataSourceDefinition{
						WonDeals: true,
						ImportStreams: []*v1.ImportStream{
							{Id: "deals", DisplayName: "Deals", SyncModes: []string{"all"}, Reader: v1.ImportReader_IMPORT_READER_EVENTS},
						},
					},
				},
				Connection: crm, ImportStreams: crm,
			},
			Read: &v1.ReadImportPageRequest{
				Account: &v1.Account{ProviderId: "read-crm", SettingsVersion: 1, Id: "1", Access: integrations.ByCredentials(nil)}, StreamId: "deals", SyncMode: "all",
			},
		}
	})
}
