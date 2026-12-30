package integrations

import (
	"context"
	"errors"
	"io"
	"iter"
	"regexp"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// WarehouseFeedExecutor keeps the tables of a Warehouse feed in a database of the customer's own.
type WarehouseFeedExecutor interface {
	// LoadWarehouseTable makes the table of target, or adds the columns it lacks, makes its views or changes
	// them to their descriptions, as far as what the customer built on them allows, and then puts the rows in.
	// Out of a table that stands it first of all takes what removals name, before a column or a view is changed:
	// nothing that refuses these keeps an erased person in the table. A table of that name without the mark of
	// the feed is left alone and refused as foreign, and so is a view: an adapter looks at the marks before it
	// writes anything.
	//
	// With a reload in target the load is a part of a load anew: all of it goes to a table beside the present
	// one, which the adapter marks with the feed and the name of the reload, and as full once its last part is
	// in. A part that is not the first finds that table or is refused as incomplete. A load without a reload
	// drops what a load anew left beside the table.
	//
	// An adapter reads removals to the end before it reads the first of rows, and rows to the end before it
	// reports a success. It returns the error that either yields. Neither can be read twice.
	//
	// A load that continues a table finds it, or is refused with missing_table before anything is written: made
	// again, the table would hold the new rows alone. A view that is missing is made again all the same.
	//
	// What was written before a failure may stay or not, as the database has it: the caller sends the same load
	// again, and that changes nothing in the end. Of two versions of a row the newer one wins in whatever order they arrive.
	//
	// Nothing of a call runs on at the server past the deadline of ctx, which every call has: an adapter
	// gives each of its statements a limit there. The end of ctx alone does not reach a statement whose
	// connection was lost. So a caller that got no answer waits for the deadline before it loads the table
	// again, and an insert cannot bring back a row removed since. After an answer nothing runs.
	LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals WarehouseRemovalList, rows WarehouseRowList) (*v1.LoadWarehouseTableResponse, error)

	// SwapWarehouseTable puts the full table of the reload in target in the place of the present one, drops the
	// old one and makes the views of target. Readers have one of the two at any time, and every view over the
	// table, the customer's own among them, reads the new one from then on. Without a full table of that reload
	// it is refused as incomplete, and the present table stays.
	//
	// It ends by the deadline of ctx as a load does. A caller that got no answer waits for the deadline and asks
	// again: when the present table came from that reload already, the adapter only finishes what is left.
	SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error)
}

// WarehouseRemovalList yields what is to be taken out of a table, once. An error ends it and the load. A nil
// one is empty.
type WarehouseRemovalList = iter.Seq2[*v1.WarehouseRemoval, error]

// WarehouseRowList yields the rows of a load, once. An error ends it and the load. A nil one is empty. The
// caller does not change a row after it was yielded, since an adapter gathers them.
type WarehouseRowList = iter.Seq2[*v1.WarehouseRow, error]

const (
	// maxWarehouseRow is in bytes. One message of the stream holds at least one row.
	maxWarehouseRow = 3 << 20
	// A message of the stream carries at most warehouseBatch items, and no further one past
	// warehouseBatchBytes.
	warehouseBatch      = 1000
	warehouseBatchBytes = 1 << 20
)

// warehouseFeedName is safe to write in the mark of a table in any database. The name of a reload has the same
// characters.
var warehouseFeedName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

// loadWarehouseTable has no method and no RPC of its own: both take two lists beside the request, which the
// three callers below add.
var loadWarehouseTable = operation[WarehouseFeedExecutor, *v1.WarehouseTableTarget, *v1.LoadWarehouseTableResponse]{
	name: "LoadWarehouseTable", timeout: MaxCallDuration,
	of:       func(p Provider) WarehouseFeedExecutor { return p.WarehouseFeed },
	declared: declaresWarehouseFeed,
	refuse: withIssue(func(issue *v1.Issue) *v1.LoadWarehouseTableResponse {
		return &v1.LoadWarehouseTableResponse{Issue: issue}
	}),
	check: invalidUnless(func(target *v1.WarehouseTableTarget) bool {
		reload := target.GetReload()
		return validWarehouseTarget(target) &&
			(reload == nil || (warehouseFeedName.MatchString(reload.GetName()) && len(target.GetViews()) == 0 && !target.GetContinues()))
	}),
	sound: func(response *v1.LoadWarehouseTableResponse) bool {
		return soundWarehouseAnswer(response, response.GetIncompleteReload() || response.GetMissingTable())
	},
}

var swapWarehouseTable = operation[WarehouseFeedExecutor, *v1.WarehouseTableTarget, *v1.SwapWarehouseTableResponse]{
	name: "SwapWarehouseTable", timeout: MaxCallDuration,
	of:     func(p Provider) WarehouseFeedExecutor { return p.WarehouseFeed },
	method: WarehouseFeedExecutor.SwapWarehouseTable,
	rpc: func(client v1.ExecutorV6ServiceClient, ctx context.Context, target *v1.WarehouseTableTarget, options ...grpc.CallOption) (*v1.SwapWarehouseTableResponse, error) {
		return client.SwapWarehouseTable(ctx, &v1.SwapWarehouseTableRequest{Target: target}, options...)
	},
	declared: declaresWarehouseFeed,
	refuse: withIssue(func(issue *v1.Issue) *v1.SwapWarehouseTableResponse {
		return &v1.SwapWarehouseTableResponse{Issue: issue}
	}),
	check: invalidUnless(func(target *v1.WarehouseTableTarget) bool {
		reload := target.GetReload()
		return validWarehouseTarget(target) && warehouseFeedName.MatchString(reload.GetName()) && !reload.GetFirst() && !reload.GetLast() &&
			!target.GetContinues()
	}),
	sound: func(response *v1.SwapWarehouseTableResponse) bool {
		return soundWarehouseAnswer(response, response.GetIncompleteReload())
	},
}

// soundWarehouseAnswer tells whether an answer that names its reason has the issue that goes with it. Refused
// is one whose reason is a table that does not stand.
func soundWarehouseAnswer(response interface {
	GetIssue() *v1.Issue
	GetForeignTable() bool
	GetForeignViews() []string
}, refused bool) bool {
	kind := response.GetIssue().GetKind()
	if refused && kind != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
		return false
	}
	foreign := response.GetForeignTable() || len(response.GetForeignViews()) != 0
	return !foreign || kind == v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
}

var declaresWarehouseFeed = withCapability(v1.Capability_CAPABILITY_WAREHOUSE_FEED)

func validateWarehouseFeed(manifest *v1.ProviderManifest) error {
	if declaresWarehouseFeed(manifest) && manifest.GetOauth() == nil && manifest.GetAccountSchemaJson() == "" {
		return errors.New("a warehouse feed requires an account that can be checked")
	}
	return nil
}

func (r *Registry) LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals WarehouseRemovalList, rows WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	load := &warehouseLoad{table: target.GetTable(), removals: removals, rows: rows}
	op := loadWarehouseTable
	op.method = func(executor WarehouseFeedExecutor, ctx context.Context, target *v1.WarehouseTableTarget) (*v1.LoadWarehouseTableResponse, error) {
		response, err := executor.LoadWarehouseTable(ctx, target, load.allRemovals, load.allRows)
		if err == nil && response.GetIssue() == nil && !load.loaded {
			return nil, errExecutorOperation
		}
		return response, err
	}
	response, err := op.run(ctx, r, target)
	// The caller's own error goes back to it, whatever the adapter made of it.
	if load.err != nil {
		return nil, load.err
	}
	return response, err
}

// warehouseLoad holds the lists of a load to what the contract says of them. It knows how far they were read
// and the error that ended them before.
type warehouseLoad struct {
	table           *v1.WarehouseTable
	removals        WarehouseRemovalList
	rows            WarehouseRowList
	removed, loaded bool
	err             error
}

func (l *warehouseLoad) allRemovals(yield func(*v1.WarehouseRemoval, error) bool) {
	if l.removals != nil {
		for removal, err := range l.removals {
			if err == nil && removal.GetRowId() <= 0 && removal.GetContactId() <= 0 {
				err = ErrInvalidRequest
			}
			if err != nil {
				l.err = err
				yield(nil, err)
				return
			}
			if removal.GetContactId() != 0 && l.table.GetContactColumn() == "" {
				continue
			}
			if !yield(removal, nil) {
				return
			}
		}
	}
	l.removed = true
}

func (l *warehouseLoad) allRows(yield func(*v1.WarehouseRow, error) bool) {
	if !l.removed {
		// A removal applied after the rows could take out one that has just come.
		yield(nil, errExecutorOperation)
		return
	}
	if l.rows != nil {
		for row, err := range l.rows {
			if err == nil && !validWarehouseRow(l.table, row) {
				err = ErrInvalidRequest
			}
			if err != nil {
				l.err = err
				yield(nil, err)
				return
			}
			if !yield(row, nil) {
				return
			}
		}
	}
	l.loaded = true
}

func (r *remote) LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals WarehouseRemovalList, rows WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	load := &warehouseLoad{table: target.GetTable(), removals: removals, rows: rows}
	op := loadWarehouseTable
	op.rpc = func(client v1.ExecutorV6ServiceClient, ctx context.Context, target *v1.WarehouseTableTarget, options ...grpc.CallOption) (*v1.LoadWarehouseTableResponse, error) {
		// The context ends with the call, which cancels the stream: that tells the server that a list broke off.
		stream, err := client.LoadWarehouseTable(ctx, options...)
		if err != nil {
			return nil, err
		}
		for message, err := range load.messages(target) {
			if err != nil {
				return nil, err
			}
			err = stream.Send(message)
			if errors.Is(err, io.EOF) {
				// The server has answered, which it may do before the end to refuse the load.
				break
			}
			if err != nil {
				return nil, err
			}
		}
		return stream.CloseAndRecv()
	}
	response, err := op.call(ctx, r, target)
	if load.err != nil {
		return nil, load.err
	}
	return response, err
}

// messages are those of the stream.
func (l *warehouseLoad) messages(target *v1.WarehouseTableTarget) iter.Seq2[*v1.LoadWarehouseTableRequest, error] {
	return func(yield func(*v1.LoadWarehouseTableRequest, error) bool) {
		if !yield(&v1.LoadWarehouseTableRequest{Part: &v1.LoadWarehouseTableRequest_Target{Target: target}}, nil) {
			return
		}
		for items, err := range warehouseBatches(l.allRemovals) {
			if !yield(&v1.LoadWarehouseTableRequest{Part: &v1.LoadWarehouseTableRequest_Removals{Removals: &v1.WarehouseRemovals{Items: items}}}, err) {
				return
			}
		}
		for items, err := range warehouseBatches(l.allRows) {
			if !yield(&v1.LoadWarehouseTableRequest{Part: &v1.LoadWarehouseTableRequest_Rows{Rows: &v1.WarehouseRows{Items: items}}}, err) {
				return
			}
		}
	}
}

// warehouseBatches groups items into what one message of the stream carries.
func warehouseBatches[Item proto.Message](items iter.Seq2[Item, error]) iter.Seq2[[]Item, error] {
	return func(yield func([]Item, error) bool) {
		var batch []Item
		size := 0
		for item, err := range items {
			if err != nil {
				yield(nil, err)
				return
			}
			bytes := proto.Size(item)
			if len(batch) == warehouseBatch || (len(batch) != 0 && size+bytes > warehouseBatchBytes) {
				if !yield(batch, nil) {
					return
				}
				batch, size = nil, 0
			}
			batch, size = append(batch, item), size+bytes
		}
		if len(batch) != 0 {
			yield(batch, nil)
		}
	}
}

func (s *server) LoadWarehouseTable(stream grpc.ClientStreamingServer[v1.LoadWarehouseTableRequest, v1.LoadWarehouseTableResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return serverError(err)
	}
	op := loadWarehouseTable
	op.method = func(executor WarehouseFeedExecutor, ctx context.Context, target *v1.WarehouseTableTarget) (*v1.LoadWarehouseTableResponse, error) {
		received := &receivedWarehouseLoad{stream: stream}
		return executor.LoadWarehouseTable(ctx, target, received.removals, received.rows)
	}
	response, err := op.serve(stream.Context(), s.executor, first.GetTarget())
	if err != nil {
		return err
	}
	return stream.SendAndClose(response)
}

// receivedWarehouseLoad reads the two lists of one stream, whose end is the client's own.
type receivedWarehouseLoad struct {
	stream grpc.ClientStreamingServer[v1.LoadWarehouseTableRequest, v1.LoadWarehouseTableResponse]
	// next is the first message of rows, which ended the removals.
	next  *v1.LoadWarehouseTableRequest
	ended bool
}

func (l *receivedWarehouseLoad) removals(yield func(*v1.WarehouseRemoval, error) bool) {
	for {
		message, err := l.stream.Recv()
		switch {
		case errors.Is(err, io.EOF):
			l.ended = true
			return
		case err != nil:
			yield(nil, err)
			return
		case message.GetRows() != nil:
			l.next = message
			return
		case message.GetRemovals() == nil:
			yield(nil, errExecutorOperation)
			return
		}
		for _, removal := range message.GetRemovals().GetItems() {
			if !yield(removal, nil) {
				return
			}
		}
	}
}

func (l *receivedWarehouseLoad) rows(yield func(*v1.WarehouseRow, error) bool) {
	if l.ended {
		return
	}
	message, err := l.next, error(nil)
	if message == nil {
		message, err = l.stream.Recv()
	}
	for ; !errors.Is(err, io.EOF); message, err = l.stream.Recv() {
		if err == nil && message.GetRows() == nil {
			// Removals come before the rows.
			err = errExecutorOperation
		}
		if err != nil {
			yield(nil, err)
			return
		}
		for _, row := range message.GetRows().GetItems() {
			if !yield(row, nil) {
				return
			}
		}
	}
}

func (r *Registry) SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	return swapWarehouseTable.run(ctx, r, target)
}

func (r *remote) SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	return swapWarehouseTable.call(ctx, r, target)
}

func (s *server) SwapWarehouseTable(ctx context.Context, req *v1.SwapWarehouseTableRequest) (*v1.SwapWarehouseTableResponse, error) {
	return swapWarehouseTable.serve(ctx, s.executor, req.GetTarget())
}

// validWarehouseTarget tells whether a request names its feed and a table as the contract describes it, less
// the columns the caller left out.
func validWarehouseTarget(target *v1.WarehouseTableTarget) bool {
	table := target.GetTable()
	record := warehouseRecordOf(table.GetName())
	if record == nil || !warehouseFeedName.MatchString(target.GetFeed()) || (target.GetOauth() != nil && len(target.GetCredentials()) != 0) ||
		table.GetKeyColumn() != record.table.GetKeyColumn() || table.GetVersionColumn() != record.table.GetVersionColumn() ||
		table.GetContactColumn() != record.table.GetContactColumn() {
		return false
	}
	named := make(map[string]bool, len(table.GetColumns()))
	for _, column := range table.GetColumns() {
		if named[column.GetName()] || !proto.Equal(column, record.columns[column.GetName()]) {
			return false
		}
		named[column.GetName()] = true
	}
	return named[table.GetKeyColumn()] && named[table.GetVersionColumn()] && (table.GetContactColumn() == "" || named[table.GetContactColumn()]) &&
		validWarehouseViews(target.GetViews(), table.GetKeyColumn(), named)
}

func validWarehouseRow(table *v1.WarehouseTable, row *v1.WarehouseRow) bool {
	if proto.Size(row) > maxWarehouseRow {
		return false
	}
	values, err := WarehouseValues(table, row)
	if err != nil {
		return false
	}
	for i, column := range table.GetColumns() {
		switch column.GetName() {
		case table.GetKeyColumn():
			if values[i].(int64) <= 0 {
				return false
			}
		case table.GetVersionColumn():
			if values[i].(int64) < 0 {
				return false
			}
		}
	}
	return true
}
