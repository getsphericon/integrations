package integrationstest

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ChangingFeedID names the ChangingFeed provider.
const ChangingFeedID = "fixture-changing-feed"

// The streams of ChangingFeed.
const (
	ChangingFeedPeople  = "people"
	ChangingFeedHistory = "history"
)

// ChangingFeed is an account fixture with no order or callback operations whose streams of customers
// and events read the changes of a period. A test changes what it holds; it lists one record a page,
// by the time of the change. Its account is CustomerFeed's.
type ChangingFeed struct {
	// Interval is what its streams declare; zero declares none.
	Interval time.Duration

	mu              sync.Mutex
	people, history map[string]feedRecord
}

type feedRecord struct {
	at        time.Time
	operation *v1.ImportOperation
}

// ChangeCustomer stores the customer as it was changed at the given time.
func (f *ChangingFeed) ChangeCustomer(customer *v1.Customer, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.people == nil {
		f.people = map[string]feedRecord{}
	}
	f.people[customer.GetExternalId()] = feedRecord{at: at, operation: &v1.ImportOperation{
		Effect: &v1.ImportOperation_Customer{Customer: proto.CloneOf(customer)},
	}}
}

// RecordEvent adds an action of the person with the given email, which occurred at the given time.
func (f *ChangingFeed) RecordEvent(id, email, action string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.history == nil {
		f.history = map[string]feedRecord{}
	}
	f.history[id] = feedRecord{at: at, operation: &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: &v1.EventSourceResult{
		MessageId: id, Email: email, Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, OccurredAt: timestamppb.New(at),
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action}},
	}}}}
}

func (f *ChangingFeed) Provider() integrations.Provider {
	return integrations.Provider{Manifest: f.Manifest(), ImportStreams: f, Options: f, Connection: f}
}

func (f *ChangingFeed) Manifest() *v1.ProviderManifest {
	manifest := (AccountFeed{}).Manifest()
	manifest.ProviderId = ChangingFeedID
	manifest.DisplayName = "Example Changing Feed"
	manifest.DataSource.ReceiveEvents = nil
	var interval *durationpb.Duration
	if f.Interval != 0 {
		interval = durationpb.New(f.Interval)
	}
	stream := func(id, name string, reader v1.ImportReader) *v1.ImportStream {
		return &v1.ImportStream{Id: id, DisplayName: name, SyncModes: []string{"all"}, Reader: reader, ReadsChanges: true, ReconcileInterval: interval}
	}
	manifest.DataSource.ImportStreams = []*v1.ImportStream{
		stream(ChangingFeedPeople, "People", v1.ImportReader_IMPORT_READER_CUSTOMERS),
		stream(ChangingFeedHistory, "History", v1.ImportReader_IMPORT_READER_EVENTS),
	}
	return manifest
}

func (*ChangingFeed) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return (CustomerFeed{}).CheckConnection(ctx, req)
}

func (*ChangingFeed) ListOptions(ctx context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return (AccountFeed{}).ListOptions(ctx, req)
}

func (f *ChangingFeed) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	account, err := f.CheckConnection(ctx, &v1.CheckConnectionRequest{Credentials: req.GetCredentials()})
	if err != nil || account.GetAccountId() != "team-42" || req.GetAccountId() != account.GetAccountId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}}, err
	}
	return f.page(req)
}

// page reads one record of a stream for an account that may read it.
func (f *ChangingFeed) page(req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	var from, until time.Time
	var err error
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		from, err = time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		if err == nil {
			until, err = time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		}
		if err != nil {
			return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	records := f.people
	if req.GetStreamId() == ChangingFeedHistory {
		records = f.history
	}
	// A position is the change time and the id of the last record given, so records of one instant are
	// told apart by their ids.
	position := func(id string) string { return records[id].at.UTC().Format("2006-01-02T15:04:05.000000000") + "|" + id }
	ids := slices.DeleteFunc(slices.Collect(maps.Keys(records)), func(id string) bool {
		at := records[id].at
		return at.Before(from) || (!until.IsZero() && !at.Before(until)) || position(id) <= string(req.GetCheckpoint())
	})
	slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(position(a), position(b)) })
	if len(ids) == 0 {
		return &v1.ReadImportPageResponse{Complete: true}, nil
	}
	page := &v1.ReadImportPageResponse{Complete: len(ids) == 1, Operations: []*v1.ImportOperation{records[ids[0]].operation}}
	if !page.GetComplete() {
		page.Checkpoint = []byte(position(ids[0]))
	}
	return page, nil
}
