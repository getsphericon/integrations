package bigquery

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
)

// removalIDs is how many ids one query names. Of 10,000 the longest are some 200 kB, and a query has 1 MB:
// https://docs.cloud.google.com/bigquery/quotas#query_jobs
const removalIDs = 10_000

// refusal ends a call that the tables in the dataset do not allow.
type refusal struct {
	foreignTable, incomplete, missing, guarded bool
	foreignViews                               []string
}

func (refusal) Error() string { return "the tables in the dataset do not allow the call" }

// yieldedError is one of the caller's own lists.
type yieldedError struct{ error }

func (e yieldedError) Unwrap() error { return e.error }

// feed is one call about one table.
type feed struct {
	*session

	target *v1.WarehouseTableTarget
	// present is the table that readers know, and views are those of the call that stand. Each is nil or missing
	// when nothing has the name.
	present *standing
	views   map[string]*standing
	// beside are the tables of loads anew.
	beside []*standing
	// left are the rows of calls that broke off.
	left []string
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

// run looks at what stands and does the work. It returns an error where a job may still run.
func (a *Adapter) run(ctx context.Context, target *v1.WarehouseTableTarget, work func(*feed) error) (*v1.Issue, refusal, error) {
	to, wrong := accountOf(target.GetCredentials())
	if wrong != "" {
		return wrongSetting(wrong), refusal{}, nil
	}
	s, err := a.open(ctx, to)
	if err == nil {
		f := &feed{session: s, target: target}
		if err = f.survey(ctx); err == nil {
			err = work(f)
		}
	}
	if err == nil {
		return nil, refusal{}, nil
	}
	if refused, ok := errors.AsType[refusal](err); ok {
		kind := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		// A feed goes on after a refused request. After the other it would stop, and its removals with it.
		if refused.incomplete || refused.missing || refused.guarded {
			kind = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
		}
		return &v1.Issue{Kind: kind}, refused, nil
	}
	if _, yielded := errors.AsType[yieldedError](err); yielded || ctx.Err() != nil || refused(err) == nil {
		return nil, refusal{}, err
	}
	return refused(err).issue, refusal{}, nil
}

func wrongSetting(name string) *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: name}
}

// together does something for each item at once, a few at a time, and returns the first error.
func together[Item any](items []Item, do func(Item) error) error {
	errs := make([]error, len(items))
	var all sync.WaitGroup
	free := make(chan struct{}, 8)
	for i, item := range items {
		free <- struct{}{}
		all.Go(func() {
			defer func() { <-free }()
			errs[i] = do(item)
		})
	}
	all.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// survey finds what stands, and refuses a name that is somebody else's.
func (f *feed) survey(ctx context.Context) error {
	table, feed := f.target.GetTable().GetName(), f.target.GetFeed()
	besides, err := f.list(ctx, table+besideInfix, table+rowsInfix)
	if err != nil {
		if missing(err) {
			return &refusedError{issue: wrongSetting(datasetSetting)}
		}
		return err
	}
	names := append([]string{table}, besides...)
	for _, described := range f.target.GetViews() {
		names = append(names, described.GetName())
	}
	var mu sync.Mutex
	stands := map[string]*standing{}
	err = together(names, func(name string) error {
		found, err := f.look(ctx, name)
		if found != nil {
			mu.Lock()
			defer mu.Unlock()
			stands[name] = found
		}
		return err
	})
	if err != nil {
		return err
	}
	f.present, f.views = stands[table], map[string]*standing{}
	refused := refusal{foreignTable: f.present != nil && !f.present.tableOf(feed)}
	for _, described := range f.target.GetViews() {
		found := stands[described.GetName()]
		if found == nil {
			continue
		}
		f.views[described.GetName()] = found
		if !found.viewOf(feed) {
			refused.foreignViews = append(refused.foreignViews, described.GetName())
		}
	}
	for _, name := range besides {
		switch found := stands[name]; {
		case found == nil || !found.tableOf(feed):
		case strings.HasPrefix(name, table+rowsInfix):
			f.left = append(f.left, name)
		default:
			f.beside = append(f.beside, found)
		}
	}
	if refused.foreignTable || len(refused.foreignViews) != 0 {
		return refused
	}
	return nil
}

// besideOf is the table of a load anew.
func (f *feed) besideOf(reload string) *standing {
	at := slices.IndexFunc(f.beside, func(found *standing) bool { return found.mark().Reload == reload })
	if at < 0 {
		return nil
	}
	return f.beside[at]
}

func (f *feed) load(ctx context.Context, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList) error {
	reload := f.target.GetReload()
	if f.target.GetContinues() && f.present == nil {
		return refusal{missing: true}
	}
	into := f.present
	if reload != nil {
		into = f.besideOf(reload.GetName())
		if into == nil && !reload.GetFirst() {
			return refusal{incomplete: true}
		}
		if reload.GetFirst() {
			into = nil
		}
	}
	// A person who was erased goes first and for good, whatever then keeps the table from a change or refuses a row.
	if err := f.remove(ctx, into, removals); err != nil {
		return err
	}
	if err := f.sweep(ctx, reload == nil || reload.GetFirst()); err != nil {
		return err
	}
	into, err := f.shape(ctx, into)
	if err != nil {
		return err
	}
	if reload == nil {
		if err := f.makeViews(ctx); err != nil {
			return err
		}
	}
	name := into.Reference.TableID
	if err := f.fill(ctx, name, rows); err != nil {
		if refused, ok := errors.AsType[refusal](err); ok && refused.guarded && reload != nil {
			f.beside = append(f.beside, into)
			return f.uncover(ctx, err)
		}
		return err
	}
	if !reload.GetLast() {
		return nil
	}
	mark := warehousemark.Mark{Feed: f.target.GetFeed(), Reload: reload.GetName()}
	full := mark
	full.Full = true
	if into.mark() == full {
		return nil
	}
	return f.describe(ctx, name, mark, full, feedsText)
}

// sweep drops what earlier calls left.
func (f *feed) sweep(ctx context.Context, abandoned bool) error {
	names := f.left
	if abandoned {
		for _, found := range f.beside {
			names = append(names, found.Reference.TableID)
		}
		f.beside = nil
	}
	f.left = nil
	return together(names, func(name string) error { return f.drop(ctx, name) })
}

// uncover drops the tables of loads anew: whoever reads the dataset sees there what the policy of the present table
// hides.
func (f *feed) uncover(ctx context.Context, refused error) error {
	if err := f.sweep(ctx, true); err != nil {
		return err
	}
	return refused
}

// shape makes the table that the rows go into, or adds the columns it lacks.
func (f *feed) shape(ctx context.Context, into *standing) (*standing, error) {
	table, reload := f.target.GetTable(), f.target.GetReload()
	if into != nil {
		return into, f.addColumns(ctx, into.Reference.TableID, lacking(into.columns(), columnsOf(table)))
	}
	name, text := table.GetName(), readersText
	if reload != nil {
		name, text = besideName(name), feedsText
	}
	return f.make(ctx, f.tableFor(name, table, warehousemark.Mark{Feed: f.target.GetFeed(), Reload: reload.GetName()}, text))
}

func (f *feed) makeViews(ctx context.Context) error {
	return together(f.target.GetViews(), func(described *v1.WarehouseView) error {
		return f.makeView(ctx, f.eventView(f.target.GetTable().GetName(), described), f.target.GetFeed(), f.views[described.GetName()])
	})
}

// remove reads all removals, also those for a table that is not there yet.
func (f *feed) remove(ctx context.Context, from *standing, removals integrations.WarehouseRemovalList) error {
	table := f.target.GetTable()
	gathered, count := map[string][]string{}, 0
	flush := func() error {
		ids := gathered
		gathered, count = map[string][]string{}, 0
		if from == nil || len(ids) == 0 {
			return nil
		}
		return f.change(ctx, f.removeIDs(from.Reference.TableID, table, ids))
	}
	for removal, err := range removals {
		if err != nil {
			return yieldedError{err}
		}
		column, id := table.GetKeyColumn(), removal.GetRowId()
		if id == 0 {
			column, id = table.GetContactColumn(), removal.GetContactId()
		}
		// A table about nobody has nothing of a Contact.
		if column == "" {
			continue
		}
		gathered[column] = append(gathered[column], strconv.FormatInt(id, 10))
		if count++; count == removalIDs {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// removeIDs takes out the rows that have one of the ids of a column in it.
func (s *session) removeIDs(from string, table *v1.WarehouseTable, ids map[string][]string) string {
	var conditions []string
	for _, column := range slices.Sorted(maps.Keys(ids)) {
		conditions = append(conditions, identifier(column)+" IN ("+strings.Join(ids[column], ", ")+")")
	}
	every := ""
	if partitioned(table) {
		// The customer can ask for a condition on the partitions:
		// https://docs.cloud.google.com/bigquery/docs/querying-partitioned-tables#require_a_partition_filter_in_queries
		every = identifier(timeColumn) + " >= " + moment(firstMoment) + " AND "
	}
	return "DELETE FROM " + s.name(from) + " WHERE " + every + "(" + strings.Join(conditions, " OR ") + ")"
}

// fill puts the rows into a table. Without any it asks Google for nothing.
func (f *feed) fill(ctx context.Context, into string, rows integrations.WarehouseRowList) error {
	var w *waiting
	defer func() {
		if w != nil {
			f.dropAfter(ctx, w.name)
		}
	}()
	for row, err := range rows {
		if err != nil {
			return yieldedError{err}
		}
		if w == nil {
			if err := f.guard(ctx, f.target.GetTable(), f.present); err != nil {
				return err
			}
			if w, err = f.await(ctx, rowsName(f.target.GetTable().GetName()), f.target.GetTable(), f.target.GetFeed()); err != nil {
				return err
			}
		}
		if err := w.add(ctx, row); err != nil {
			return err
		}
	}
	if w == nil {
		return nil
	}
	if err := w.arrive(ctx); err != nil {
		return err
	}
	return f.change(ctx, w.settle(into)...)
}

// guard refuses a table from which not everybody may read everything. The rows of a load, and those of a load anew,
// lie for a while in tables beside it, where whoever reads the dataset would see them all:
// https://docs.cloud.google.com/bigquery/docs/row-level-security-intro
func (s *session) guard(ctx context.Context, table *v1.WarehouseTable, present *standing) error {
	if present == nil {
		return nil
	}
	if slices.ContainsFunc(present.columns(), column.guarded) {
		return refusal{guarded: true}
	}
	// Its policies are shown only to an owner of the data, but a query says that it met one:
	// https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/Job#rowlevelsecuritystatistics
	// This one reads no column, so that Google charges it for the least there is.
	query := "SELECT COUNT(*) FROM " + s.name(present.Reference.TableID)
	if partitioned(table) {
		query += " WHERE " + identifier(timeColumn) + " < " + moment(firstMoment)
	}
	done, err := s.query(ctx, query)
	if err != nil {
		return err
	}
	if done.Statistics.RowLevelSecurity.Applied {
		return refusal{guarded: true}
	}
	return nil
}

// swap gives the present table the rows of the one beside it. It stays the same table, with all that the customer
// has put on it, and readers see the old rows or the new ones. A swap that was cut off is done again from the start.
func (f *feed) swap(ctx context.Context) error {
	table, reload := f.target.GetTable(), f.target.GetReload().GetName()
	name := table.GetName()
	if f.present == nil || f.present.mark().Reload != reload {
		if err := f.guard(ctx, table, f.present); err != nil {
			if _, ok := errors.AsType[refusal](err); ok {
				return f.uncover(ctx, err)
			}
			return err
		}
		full := f.besideOf(reload)
		if full == nil || !full.mark().Full {
			return refusal{incomplete: true}
		}
		done := warehousemark.Mark{Feed: f.target.GetFeed(), Reload: reload}
		if f.present == nil {
			if err := f.addColumns(ctx, full.Reference.TableID, lacking(full.columns(), columnsOf(table))); err != nil {
				return err
			}
			// Nothing of the customer's is on a table that is not there.
			if err := f.copy(ctx, name, full.Reference.TableID, done, readersText, partitioned(table)); err != nil {
				return err
			}
		} else if err := f.replaceBy(ctx, full, done); err != nil {
			return err
		}
	}
	if err := f.makeViews(ctx); err != nil {
		return err
	}
	return f.sweep(ctx, true)
}

// replaceBy gives the present table the rows of a full one in place of its own. TRUNCATE leaves it its policies:
// https://docs.cloud.google.com/bigquery/docs/using-row-level-security-with-features
func (f *feed) replaceBy(ctx context.Context, full *standing, done warehousemark.Mark) error {
	table := f.target.GetTable()
	name := table.GetName()
	if err := f.addColumns(ctx, name, lacking(f.present.columns(), columnsOf(table))); err != nil {
		return err
	}
	// A column that came with a later version of the feed is not in a table begun before it.
	columns := identifiers(namesOf(slices.DeleteFunc(columnsOf(table), func(wanted column) bool { return len(lacking(full.columns(), []column{wanted})) != 0 })))
	err := f.change(ctx, "TRUNCATE TABLE "+f.name(name),
		"INSERT INTO "+f.name(name)+" ("+columns+") SELECT "+columns+" FROM "+f.name(full.Reference.TableID))
	if err != nil {
		return err
	}
	return f.describe(ctx, name, f.present.mark(), done, readersText)
}
