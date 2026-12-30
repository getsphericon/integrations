package postgres

import (
	"context"
	"errors"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"
)

const (
	// What one statement takes. It is far below what the server takes in a message, 1 GB, and holds the memory down
	// on both sides.
	insertRows  = 10_000
	insertBytes = 8 << 20
	removalIDs  = 10_000
)

// refusal ends a call before anything was written.
type refusal struct {
	foreignTable, incomplete, missing, missingSchema bool
	foreignViews                                     []string
}

func (refusal) Error() string { return "the tables in the schema do not allow the call" }

// yieldedError is one of the caller's own lists.
type yieldedError struct{ error }

func (e yieldedError) Unwrap() error { return e.error }

// feed is one call about one table.
type feed struct {
	*session

	target *v1.WarehouseTableTarget
	place  place
	// stands is what has the names of the table and of the views of the call.
	stands map[string]standing
}

func (a *Adapter) LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	issue, refused, err := a.feed(ctx, target, func(f *feed) error { return f.load(ctx, removals, rows) })
	if err != nil {
		return nil, err
	}
	return &v1.LoadWarehouseTableResponse{
		Issue: issue, ForeignTable: refused.foreignTable, ForeignViews: refused.foreignViews,
		IncompleteReload: refused.incomplete, MissingTable: refused.missing,
	}, nil
}

func (a *Adapter) SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	issue, refused, err := a.feed(ctx, target, func(f *feed) error { return f.swap(ctx) })
	if err != nil {
		return nil, err
	}
	return &v1.SwapWarehouseTableResponse{
		Issue: issue, ForeignTable: refused.foreignTable, ForeignViews: refused.foreignViews, IncompleteReload: refused.incomplete,
	}, nil
}

// feed does the work of a call. It returns an error where a statement may still run at the server.
func (a *Adapter) feed(ctx context.Context, target *v1.WarehouseTableTarget, work func(*feed) error) (*v1.Issue, refusal, error) {
	to, ok := a.accountOf(target.GetCredentials())
	if !ok {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}, refusal{}, nil
	}
	if !to.takesFeed() {
		return wrongSetting(schemaSetting), refusal{}, nil
	}
	db, err := a.openFeed(ctx, to)
	if err != nil {
		if ctx.Err() != nil {
			return nil, refusal{}, ctx.Err()
		}
		return feedIssueOf(err), refusal{}, nil
	}
	defer db.close(ctx)
	err = work(&feed{session: db, target: target, place: placeOf(target.GetTable().GetName())})
	if err == nil {
		return nil, refusal{}, nil
	}
	if refused, ok := errors.AsType[refusal](err); ok {
		if refused.missingSchema {
			return wrongSetting(schemaSetting), refusal{}, nil
		}
		kind := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		if refused.incomplete || refused.missing {
			kind = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
		}
		return &v1.Issue{Kind: kind}, refused, nil
	}
	_, yielded := errors.AsType[yieldedError](err)
	_, lost := errors.AsType[lostError](err)
	if _, answered := errors.AsType[*pgconn.PgError](err); yielded || lost || !answered || ctx.Err() != nil {
		return nil, refusal{}, err
	}
	return feedIssueOf(err), refusal{}, nil
}

// survey finds what stands, and refuses a name that is somebody else's.
func (f *feed) survey(ctx context.Context, t *transaction) error {
	names := f.place.names()
	for _, described := range f.target.GetViews() {
		names = append(names, described.GetName())
	}
	there, err := t.schemaStands(ctx)
	if err != nil {
		return err
	}
	// Its tables are gone with it, and the first thing to do is to make it again.
	if !there {
		return refusal{missingSchema: true}
	}
	if f.stands, err = t.look(ctx, names); err != nil {
		return err
	}
	refused := refusal{foreignTable: foreign(f.place, f.stands, f.target.GetFeed())}
	for _, described := range f.target.GetViews() {
		if stands, there := f.stands[described.GetName()]; there && !stands.viewOf(f.target.GetFeed()) {
			refused.foreignViews = append(refused.foreignViews, described.GetName())
		}
	}
	if refused.foreignTable || len(refused.foreignViews) != 0 {
		return refused
	}
	return nil
}

func (f *feed) load(ctx context.Context, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) error {
	reload := f.target.GetReload()
	into := f.place.rows
	if reload != nil {
		into = f.place.beside
	}
	err := f.change(ctx, f.place.plain, func(t *transaction) error {
		if err := f.survey(ctx, t); err != nil {
			return err
		}
		if _, there := f.stands[f.place.rows]; f.target.GetContinues() && !there {
			return refusal{missing: true}
		}
		beside, there := f.stands[f.place.beside]
		if reload != nil && !reload.GetFirst() && (!there || beside.Reload != reload.GetName()) {
			return refusal{incomplete: true}
		}
		if there && (reload == nil || reload.GetFirst()) {
			if err := t.drop(ctx, f.place.beside); err != nil {
				return err
			}
			delete(f.stands, f.place.beside)
		}
		return f.shape(ctx, t, into)
	})
	if err != nil {
		return err
	}
	if err := f.makeViews(ctx); err != nil {
		return err
	}
	// Readers see all of a load or nothing, and wait for none of it.
	return f.transact(ctx, transactionOptions{table: f.place.plain}, func(t *transaction) error {
		if err := f.remove(ctx, t, into, removals); err != nil {
			return err
		}
		if err := f.fill(ctx, t, into, rows); err != nil {
			return err
		}
		if !reload.GetLast() {
			return nil
		}
		full := warehousemark.Mark{Feed: f.target.GetFeed(), Reload: reload.GetName(), Full: true}
		return t.run(ctx, t.commentOn("TABLE", into, full, f.place.text()))
	})
}

// shape makes the table, or adds the columns it lacks, and the view in front of it. A table beside the present one
// has none.
func (f *feed) shape(ctx context.Context, t *transaction, name string) error {
	table := f.target.GetTable()
	stands, there := f.stands[name]
	front, shown := f.stands[f.place.plain]
	lacks := lacking(stands.columns, columnsOf(table))
	columns := append(stands.columns, lacks...)
	made := t.plainView(f.place, f.place.rows, columns)
	current := name == f.place.beside || shown && front.View == made.digest()
	if there && len(lacks) == 0 && current {
		return nil
	}
	if shown && name == f.place.rows {
		if err := t.shut(ctx, f.place.plain); err != nil {
			return err
		}
	}
	var err error
	if there {
		err = t.addColumns(ctx, name, lacks)
	} else {
		err = t.createTable(ctx, name, table, warehousemark.Mark{Feed: f.target.GetFeed(), Reload: f.target.GetReload().GetName()}, f.place.text())
	}
	if err != nil || current {
		return err
	}
	return t.make(ctx, made, f.target.GetFeed(), front)
}

// makeViews makes the views of the call or changes them, each in a transaction of its own: one that held several
// could stop a reader that holds another, and wait for it.
func (f *feed) makeViews(ctx context.Context) error {
	for _, described := range f.target.GetViews() {
		err := f.change(ctx, f.place.plain, func(t *transaction) error {
			made, stands := t.eventView(f.place.plain, described), f.stands[described.GetName()]
			if stands.View == made.digest() {
				return nil
			}
			return t.make(ctx, made, f.target.GetFeed(), stands)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *feed) remove(ctx context.Context, t *transaction, from string, removals integrations.WarehouseRemovalList) error {
	key, contact := f.target.GetTable().GetKeyColumn(), f.target.GetTable().GetContactColumn()
	gathered := map[string][]int64{}
	for removal, err := range removals {
		if err != nil {
			return yieldedError{err}
		}
		column, id := key, removal.GetRowId()
		if id == 0 {
			column, id = contact, removal.GetContactId()
		}
		gathered[column] = append(gathered[column], id)
		if len(gathered[column]) == removalIDs {
			if err := t.remove(ctx, from, column, gathered[column]); err != nil {
				return err
			}
			gathered[column] = nil
		}
	}
	for column, ids := range gathered {
		if err := t.remove(ctx, from, column, ids); err != nil {
			return err
		}
	}
	return nil
}

func (f *feed) fill(ctx context.Context, t *transaction, into string, rows integrations.WarehouseRowList) error {
	table := f.target.GetTable()
	var gathered []row
	// at is where the row of an id is among those gathered: a statement takes one of each.
	at, size := map[int64]int{}, 0
	for given, err := range rows {
		if err != nil {
			return yieldedError{err}
		}
		next, err := rowOf(table, given)
		if err != nil {
			return yieldedError{err}
		}
		size += proto.Size(given)
		if place, twice := at[next.id]; !twice {
			at[next.id] = len(gathered)
			gathered = append(gathered, next)
		} else if gathered[place].version <= next.version {
			gathered[place] = next
		}
		if len(gathered) == insertRows || size >= insertBytes {
			if err := t.upsert(ctx, into, table, gathered); err != nil {
				return err
			}
			gathered, size = nil, 0
			clear(at)
		}
	}
	return t.upsert(ctx, into, table, gathered)
}

// swap gives the view in front of the rows the new table, which takes the name of the old one. All of it is one
// transaction, so a swap that was cut off has done nothing or everything, and the mark of the table tells which.
func (f *feed) swap(ctx context.Context) error {
	name := f.target.GetReload().GetName()
	err := f.change(ctx, f.place.plain, func(t *transaction) error {
		if err := f.survey(ctx, t); err != nil {
			return err
		}
		present, stands := f.stands[f.place.rows]
		if present.Reload == name {
			return nil
		}
		full, there := f.stands[f.place.beside]
		if !there || full.Reload != name || !full.Full {
			return refusal{incomplete: true}
		}
		return f.exchange(ctx, t, present, stands, full)
	})
	if err != nil {
		return err
	}
	return f.makeViews(ctx)
}

func (f *feed) exchange(ctx context.Context, t *transaction, present standing, stands bool, full standing) error {
	front, shown := f.stands[f.place.plain]
	if shown {
		if err := t.shut(ctx, f.place.plain); err != nil {
			return err
		}
	}
	// A column that only the old table has stays, empty: a view cannot lose one that another view reads.
	extra := lacking(full.columns, present.columns)
	if err := t.addColumns(ctx, f.place.beside, extra); err != nil {
		return err
	}
	if err := t.make(ctx, t.plainView(f.place, f.place.beside, append(full.columns, extra...)), f.target.GetFeed(), front); err != nil {
		return err
	}
	if stands {
		if err := t.drop(ctx, f.place.rows); err != nil {
			return err
		}
	}
	return t.run(ctx, "ALTER TABLE "+t.name(f.place.beside)+" RENAME TO "+identifier(f.place.rows))
}
