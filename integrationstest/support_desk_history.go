package integrationstest

import (
	"context"
	"encoding/json"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// HistorySupportDesk adds two historical streams to the manual callback fixture.
type HistorySupportDesk struct {
	SupportDesk
	PersonEmail string
}

func (h HistorySupportDesk) Provider() integrations.Provider {
	return integrations.Provider{Manifest: h.Manifest(), Callbacks: h, ImportStreams: h, Connection: h}
}

func (HistorySupportDesk) Manifest() *v1.ProviderManifest {
	out := (SupportDesk{}).Manifest()
	out.AccountSchemaJson = `{"type":"object","additionalProperties":false,"required":["apiKey"],"properties":{"apiKey":{"type":"string","title":"API key","minLength":1,"writeOnly":true}}}`
	out.DataSource.ImportStreams = []*v1.ImportStream{
		{Id: "closures", DisplayName: "Ticket closures", SyncModes: []string{"backfill"}, Reader: v1.ImportReader_IMPORT_READER_EVENTS},
		{Id: "replies", DisplayName: "Ticket replies", SyncModes: []string{"backfill"}, Reader: v1.ImportReader_IMPORT_READER_EVENTS},
	}
	return out
}

func (HistorySupportDesk) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if req.GetAccount().GetCredentials().GetValues()["apiKey"] != "desk-key" {
		return &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		}, nil
	}
	return &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: "desk-42",
	}, nil
}

func (h HistorySupportDesk) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	account, err := h.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: req.GetAccount()})
	if err != nil || account.GetAccountId() == "" || req.GetAccount().GetId() != account.GetAccountId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, err
	}
	switch req.GetStreamId() {
	case "replies":
		if len(req.GetCheckpoint()) == 0 {
			return &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
				deskHistoryEvent("history-reply", h.PersonEmail, "Ticket Replied", "reply-a"),
			}}, nil
		}
	case "closures":
		first := deskHistoryEvent("history-one", h.PersonEmail, "Ticket Closed", "old-a")
		switch string(req.GetCheckpoint()) {
		case "":
			return &v1.ReadImportPageResponse{Checkpoint: []byte{0, 0xff, 42}, Operations: []*v1.ImportOperation{first}}, nil
		case "\x00\xff*":
			return &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
				deskHistoryEvent("history-two", h.PersonEmail, "Ticket Closed", "old-b"),
				first,
				deskHistoryEvent("history-unknown", "unknown-desk-person@example.com", "Ticket Closed", "old-c"),
			}}, nil
		}
	}
	return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
}

func deskHistoryEvent(id, email, action, ticket string) *v1.ImportOperation {
	properties, _ := json.Marshal(map[string]string{"ticket": ticket})
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
		MessageId: id, Email: email, Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK,
		OccurredAt: timestamppb.New(time.Date(2024, time.December, 1, 12, 34, 56, 0, time.UTC)),
		Operation:  &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
	}}}
}
