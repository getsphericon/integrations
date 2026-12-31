package clickhouse

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/getsphericon/integrations/warehouse"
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
	foreignTable, incomplete, missing bool
	foreignViews                      []string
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
	// names are those of the table and of the views of the call, and stands is what stands under them.
	names  []string
	stands map[string]standing
	views  []view
}

func (a *Adapter) LoadWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) (*v1.LoadWarehouseTableResponse, error) {
	issue, refused, err := a.run(ctx, target, func(f *feed) error { return f.load(ctx, removals, rows) })
	if err != nil {
		return nil, err
	}
	return &v1.LoadWarehouseTableResponse{
		Issue: issue, ForeignTable: refused.foreignTable, ForeignViews: refused.foreignViews,
		IncompleteReload: refused.incomplete, MissingTable: refused.missing,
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
	to, wrong := accountOf(target.GetAccount().GetCredentials().GetValues())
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
		if refused.incomplete || refused.missing {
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
	if _, unseen := errors.AsType[unseenError](err); unseen {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: accessDenied}, refusal{}, nil
	}
	return issueOf(err), refusal{}, nil
}

// survey finds what stands, and refuses a name that is somebody else's.
func (f *feed) survey(ctx context.Context) error {
	f.names = f.place.names()
	for _, described := range f.target.GetViews() {
		made := viewOver(f.place.plain, described)
		f.views, f.names = append(f.views, made), append(f.names, made.name)
	}
	blind := f.see(ctx)
	if _, unseen := errors.AsType[unseenError](blind); blind != nil && !unseen {
		return blind
	}
	refused := refusal{foreignTable: foreign(f.place, f.stands, f.target.GetFeed())}
	for _, made := range f.views {
		if stands, there := f.stands[made.name]; there && !stands.viewOf(f.target.GetFeed()) {
			refused.foreignViews = append(refused.foreignViews, made.name)
		}
	}
	// What is seen is there, whatever else is hidden.
	if refused.foreignTable || len(refused.foreignViews) != 0 {
		return refused
	}
	return blind
}

// unseenError is the answer to a user from whom the server may hide what stands.
type unseenError struct{}

func (unseenError) Error() string { return "the user may not see every table of the database" }

// see finds what stands. The server leaves out of its lists what the user has no right on, so a table that is
// not in them is known to be gone only while the user may see every table of the database, with its columns:
// https://clickhouse.com/docs/reference/statements/grant#show
func (f *feed) see(ctx context.Context) error {
	var err error
	if f.stands, err = f.look(ctx, f.names); err != nil {
		return err
	}
	if all, err := f.granted(ctx, nil, "SHOW TABLES", "SHOW COLUMNS"); err != nil {
		return err
	} else if !all {
		return unseenError{}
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
	// A swap that was cut off leaves the present table or the new one under this name, never neither.
	if _, stands := f.stands[at]; f.target.GetContinues() && !stands {
		return refusal{missing: true}
	}
	beside, there := f.stands[f.place.beside]
	if reload != nil && !reload.GetFirst() && (!there || beside.Reload != reload.GetName()) {
		return refusal{incomplete: true}
	}
	// What was left goes before a removal: an EXCHANGE that comes late could still put it in the place of the rows.
	var left error
	if reload == nil || reload.GetFirst() {
		for _, name := range []string{f.place.beside, f.place.old} {
			err := f.discard(ctx, name)
			if _, lost := errors.AsType[lostError](err); lost {
				return err
			}
			left = cmp.Or(left, err)
		}
	}
	if reload != nil {
		at = f.place.beside
	}
	// A person who was erased waits for no change, which a missing right could keep from being made on every retry.
	// Only a table that lacks the column to find them by gets it first.
	stands, removed := f.stands[at]
	if contact := f.target.GetTable().GetContactColumn(); contact != "" && !slices.Contains(stands.columns, contact) {
		removed = false
	}
	if removed {
		if err := f.remove(ctx, at, removals); err != nil {
			return err
		}
	}
	if left != nil {
		return left
	}
	if err := f.shape(ctx, at); err != nil {
		return err
	}
	if reload == nil {
		if err := f.makeViews(ctx, f.stands[at].columns); err != nil {
			return err
		}
	}
	// The list can be read only once.
	if !removed {
		if err := f.remove(ctx, at, removals); err != nil {
			return err
		}
	}
	if err := f.fill(ctx, at, rows); err != nil {
		return err
	}
	if !reload.GetLast() {
		return nil
	}
	full := warehousemark.Mark{Feed: f.target.GetFeed(), Reload: reload.GetName(), Full: true}
	return f.write(ctx, "ALTER TABLE "+identifier(at)+" MODIFY COMMENT "+literal(full.Comment(f.place.text())))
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
		stands.Mark = warehousemark.Mark{Feed: f.target.GetFeed(), Reload: f.target.GetReload().GetName()}
		statement = createTable(name, table, stands.Comment(f.place.text()))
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
		if there && stands.View == warehousemark.Digest(made.query) {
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
		values, err := warehouse.Values(table, row)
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
//
// The EXCHANGE of a call that was lost can still come, also after the one of this call, and undo it. So the
// replaced table is dropped under a name that no EXCHANGE has, and only once its mark there says that it is
// the old one. If it is the new one, it goes back beside the present one and the swap begins again.
func (f *feed) swap(ctx context.Context) error {
	name, at := f.target.GetReload().GetName(), f.place
	complete := func(table string) bool { return f.stands[table].Reload == name && f.stands[table].Full }
	for {
		_, present := f.stands[at.rows]
		_, beside := f.stands[at.beside]
		switch {
		case f.stands[at.rows].Reload == name && beside:
			if err := f.discard(ctx, at.old); err != nil {
				return err
			}
			if err := f.move(ctx, at.beside, at.old); err != nil {
				return err
			}
			if err := f.see(ctx); err != nil {
				return err
			}
		case f.stands[at.rows].Reload == name:
			if err := f.discard(ctx, at.old); err != nil {
				return err
			}
			return f.makeViews(ctx, f.stands[at.rows].columns)
		case complete(at.beside) && present:
			if err := f.write(ctx, exchange(at.rows, at.beside)); err != nil {
				return err
			}
			f.stands[at.rows], f.stands[at.beside] = f.stands[at.beside], f.stands[at.rows]
		case complete(at.beside):
			if err := f.move(ctx, at.beside, at.rows); err != nil {
				return err
			}
		case complete(at.old) && !beside:
			if err := f.move(ctx, at.old, at.beside); err != nil {
				return err
			}
		default:
			return refusal{incomplete: true}
		}
	}
}

func (f *feed) move(ctx context.Context, from, to string) error {
	if err := f.write(ctx, rename(from, to)); err != nil {
		return err
	}
	f.stands[to] = f.stands[from]
	delete(f.stands, from)
	return nil
}

// discard drops a table of the feed, if it stands.
func (f *feed) discard(ctx context.Context, name string) error {
	if _, there := f.stands[name]; !there {
		return nil
	}
	if err := f.drop(ctx, name); err != nil {
		return err
	}
	delete(f.stands, name)
	return nil
}
