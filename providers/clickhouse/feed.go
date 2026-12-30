package clickhouse

import (
	"context"
	"errors"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// An insert makes at least one part, which the server then has to merge, so a load goes in as few as the
	// memory allows: https://clickhouse.com/docs/concepts/features/operations/insert/inserting-data
	insertRows  = 50_000
	insertBytes = 16 << 20
	// A list of 64-bit ids of this length stays far below max_query_size.
	removalIDs = 5000
)

// refusal ends a call before anything was written.
type refusal struct {
	foreignTable, incomplete bool
	foreignViews             []string
}

func (refusal) Error() string { return "the tables in the database do not allow the call" }

// yieldedError is one of the caller's own lists.
type yieldedError struct{ error }

func (e yieldedError) Unwrap() error { return e.error }

// feed is one call about one table.
type feed struct {
	*session
	target *v1.WarehouseTableTarget
	place  place
	stands map[string]standing
	views  []view
}

func (a *Adapter) LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	issue, refused, err := a.run(ctx, target, func(f *feed) error { return f.load(ctx, removals, rows) })
	if err != nil {
		return nil, err
	}
	return &v1.LoadWarehouseTableResponse{
		Issue: issue, ForeignTable: refused.foreignTable, ForeignViews: refused.foreignViews, IncompleteReload: refused.incomplete,
	}, nil
}

func (a *Adapter) SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	issue, refused, err := a.run(ctx, target, func(f *feed) error { return f.swap(ctx) })
	if err != nil {
		return nil, err
	}
	return &v1.SwapWarehouseTableResponse{
		Issue: issue, ForeignTable: refused.foreignTable, ForeignViews: refused.foreignViews, IncompleteReload: refused.incomplete,
	}, nil
}

// run looks at the marks and does the work. It returns an error where a statement may still run at the server.
func (a *Adapter) run(ctx context.Context, target *v1.WarehouseTableTarget, work func(*feed) error) (*v1.Issue, refusal, error) {
	to, wrong := accountOf(target.GetCredentials())
	if wrong != "" {
		return wrongSetting(wrong), refusal{}, nil
	}
	db, err := a.open(to)
	if err != nil {
		return issueOf(err), refusal{}, nil
	}
	defer db.close()
	f := &feed{session: db, target: target, place: placeOf(target.GetTable().GetName())}
	if err = f.survey(ctx); err == nil {
		err = work(f)
	}
	if err == nil {
		return nil, refusal{}, nil
	}
	if refused, ok := errors.AsType[refusal](err); ok {
		kind := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		if refused.incomplete {
			kind = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
		}
		return &v1.Issue{Kind: kind}, refused, nil
	}
	if _, lost := errors.AsType[lostError](err); lost || ctx.Err() != nil {
		return nil, refusal{}, err
	}
	if _, yielded := errors.AsType[yieldedError](err); yielded {
		return nil, refusal{}, err
	}
	return issueOf(err), refusal{}, nil
}

// survey finds what stands, and refuses a name that is somebody else's.
func (f *feed) survey(ctx context.Context) error {
	names := f.place.names()
	for _, described := range f.target.GetViews() {
		made := eventView(described)
		f.views, names = append(f.views, made), append(names, made.name)
	}
	var err error
	if f.stands, err = f.look(ctx, names); err != nil {
		return err
	}
	refused := refusal{foreignTable: foreign(f.place, f.stands, f.target.GetFeed())}
	for _, made := range f.views {
		if stands, there := f.stands[made.name]; there && !stands.viewOf(f.target.GetFeed()) {
			refused.foreignViews = append(refused.foreignViews, made.name)
		}
	}
	if refused.foreignTable || len(refused.foreignViews) != 0 {
		return refused
	}
	return nil
}

// foreign tells whether one of the names a table needs is taken by what this feed did not make.
func foreign(at place, stands map[string]standing, feed string) bool {
	for _, name := range at.names() {
		stands, there := stands[name]
		own := stands.tableOf(feed)
		if at.paired() && name == at.plain {
			own = stands.viewOf(feed)
		}
		if there && !own {
			return true
		}
	}
	return false
}

func (f *feed) load(ctx context.Context, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) error {
	at, reload := f.place.rows, f.target.GetReload()
	beside, there := f.stands[f.place.beside]
	if reload != nil && !reload.GetFirst() && (!there || beside.reload != reload.GetName()) {
		return refusal{incomplete: true}
	}
	if there && (reload == nil || reload.GetFirst()) {
		if err := f.drop(ctx, f.place.beside); err != nil {
			return err
		}
		delete(f.stands, f.place.beside)
	}
	if reload != nil {
		at = f.place.beside
	}
	if err := f.shape(ctx, at); err != nil {
		return err
	}
	if reload == nil {
		if err := f.makeViews(ctx, f.stands[at].columns); err != nil {
			return err
		}
	}
	if err := f.remove(ctx, at, removals); err != nil {
		return err
	}
	if err := f.fill(ctx, at, rows); err != nil {
		return err
	}
	if !reload.GetLast() {
		return nil
	}
	full := mark{feed: f.target.GetFeed(), reload: reload.GetName(), full: true}
	return f.write(ctx, "ALTER TABLE "+identifier(at)+" MODIFY COMMENT "+literal(full.comment(f.place.text())))
}

// shape makes the table, or adds the columns it lacks.
func (f *feed) shape(ctx context.Context, name string) error {
	table := f.target.GetTable()
	stands, there := f.stands[name]
	lacking := slices.DeleteFunc(slices.Clone(table.GetColumns()), func(column *v1.WarehouseColumn) bool {
		return slices.Contains(stands.columns, column.GetName())
	})
	var statement string
	switch {
	case !there:
		stands.mark = mark{feed: f.target.GetFeed(), reload: f.target.GetReload().GetName()}
		statement = createTable(name, table, stands.comment(f.place.text()))
	case len(lacking) != 0:
		statement = addColumns(name, lacking)
	default:
		return nil
	}
	if err := f.write(ctx, statement); err != nil {
		return err
	}
	for _, column := range lacking {
		stands.columns = append(stands.columns, column.GetName())
	}
	f.stands[name] = stands
	return nil
}

// makeViews makes the views of the call, and the one in front of the rows, which shows every column that
// stands. What a call before left undone between the two is done here too.
func (f *feed) makeViews(ctx context.Context, columns []string) error {
	views := f.views
	if f.place.paired() {
		views = append([]view{pairView(f.place, columns)}, views...)
	}
	for _, made := range views {
		stands, there := f.stands[made.name]
		if there && stands.view == made.digest() {
			continue
		}
		if err := f.write(ctx, made.create(f.target.GetFeed(), there)); err != nil {
			return err
		}
	}
	return nil
}

func (f *feed) remove(ctx context.Context, from string, removals integrations.WarehouseRemovalList) error {
	table := f.target.GetTable()
	var ids, contacts []int64
	for removal, err := range removals {
		if err != nil {
			return yieldedError{err}
		}
		if id := removal.GetRowId(); id != 0 {
			ids = append(ids, id)
		} else if table.GetContactColumn() == table.GetKeyColumn() {
			ids = append(ids, removal.GetContactId())
		} else {
			contacts = append(contacts, removal.GetContactId())
		}
		if len(ids) == removalIDs {
			if err := f.removeRows(ctx, from, table.GetKeyColumn(), ids); err != nil {
				return err
			}
			ids = nil
		}
		if len(contacts) == removalIDs {
			if err := f.removeContacts(ctx, from, contacts); err != nil {
				return err
			}
			contacts = nil
		}
	}
	if err := f.removeRows(ctx, from, table.GetKeyColumn(), ids); err != nil {
		return err
	}
	return f.removeContacts(ctx, from, contacts)
}

// removeRows waits until the rows are gone. A removal that runs past its limit goes on at the server, which
// does no harm: it takes out only rows that were there when it began, never one that a later load brings back.
// See https://clickhouse.com/docs/reference/statements/alter#mutations
func (f *feed) removeRows(ctx context.Context, from, column string, ids []int64) error {
	for ids := range slices.Chunk(ids, removalIDs) {
		if err := f.write(ctx, "DELETE FROM "+identifier(from)+" WHERE "+identifier(column)+" IN ("+integers(ids)+")"); err != nil {
			return err
		}
	}
	return nil
}

// removeContacts takes out the rows that carry one of the Contacts now. An older version of such a row can
// still be there without the Contact's id, from before the person was known: once the newer one is gone, it
// would be the newest and come back. So such a row is taken out by its id first.
func (f *feed) removeContacts(ctx context.Context, from string, contacts []int64) error {
	if len(contacts) == 0 {
		return nil
	}
	key, contact := identifier(f.target.GetTable().GetKeyColumn()), identifier(f.target.GetTable().GetContactColumn())
	table, list := identifier(from), integers(contacts)
	var ids []int64
	err := f.read(ctx, "SELECT DISTINCT "+key+" FROM "+table+" WHERE ("+contact+" IS NULL OR "+contact+" NOT IN ("+list+")) AND "+
		key+" IN (SELECT "+key+" FROM "+table+" FINAL WHERE "+contact+" IN ("+list+"))",
		func(row driver.Rows) error {
			var id int64
			err := row.Scan(&id)
			ids = append(ids, id)
			return err
		})
	if err != nil {
		return err
	}
	if err := f.removeRows(ctx, from, f.target.GetTable().GetKeyColumn(), ids); err != nil {
		return err
	}
	return f.removeRows(ctx, from, f.target.GetTable().GetContactColumn(), contacts)
}

func (f *feed) fill(ctx context.Context, into string, rows integrations.WarehouseRowList) error {
	table := f.target.GetTable()
	var gathered [][]any
	size := 0
	for row, err := range rows {
		if err != nil {
			return yieldedError{err}
		}
		values, err := integrations.WarehouseValues(table, row)
		if err != nil {
			return yieldedError{err}
		}
		fit(table.GetColumns(), values)
		gathered, size = append(gathered, values), size+proto.Size(row)
		if len(gathered) == insertRows || size >= insertBytes {
			if err := f.insert(ctx, into, table.GetColumns(), gathered); err != nil {
				return err
			}
			gathered, size = nil, 0
		}
	}
	if len(gathered) == 0 {
		return nil
	}
	return f.insert(ctx, into, table.GetColumns(), gathered)
}

// swap goes by the marks, so it finishes what an earlier one left undone.
func (f *feed) swap(ctx context.Context) error {
	name := f.target.GetReload().GetName()
	present, there := f.stands[f.place.rows]
	if !there || present.reload != name {
		beside, loaded := f.stands[f.place.beside]
		if !loaded || beside.reload != name || !beside.full {
			return refusal{incomplete: true}
		}
		if err := f.exchange(ctx, there); err != nil {
			return err
		}
		f.stands[f.place.rows], f.stands[f.place.beside] = beside, present
		if !there {
			delete(f.stands, f.place.beside)
		}
	}
	// It is the old table now, or was left there by an earlier swap.
	if _, left := f.stands[f.place.beside]; left {
		if err := f.drop(ctx, f.place.beside); err != nil {
			return err
		}
	}
	return f.makeViews(ctx, f.stands[f.place.rows].columns)
}

// exchange is atomic, and what reads the table by its name reads the new one from then on:
// https://clickhouse.com/docs/reference/statements/exchange
func (f *feed) exchange(ctx context.Context, there bool) error {
	present, beside := identifier(f.place.rows), identifier(f.place.beside)
	if !there {
		return f.write(ctx, "RENAME TABLE "+beside+" TO "+present)
	}
	return f.write(ctx, "EXCHANGE TABLES "+present+" AND "+beside)
}
