package integrations

import (
	"context"
	"iter"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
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
