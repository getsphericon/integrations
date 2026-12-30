package integrationstest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
	"google.golang.org/protobuf/proto"
)

// WarehouseID names the Warehouse provider.
const WarehouseID = "fixture-warehouse"

const warehousePassword = "fixture-warehouse-password"

var (
	// errTableGone ends a load whose table was dropped under it.
	errTableGone  = errors.New("the fixture's table was dropped")
	errAnswerLost = errors.New("the fixture lost the answer")
)

// reloadedSuffix ends the name of the table that a load anew fills beside the present one.
const reloadedSuffix = "__new"

// Warehouse is a server of databases in memory that takes a Warehouse feed. It keeps the promises of the
// contract, which WarehouseSuite holds it to, so a caller's tests put it behind their executor and read what
// a customer's database would hold. Its zero value is ready.
type Warehouse struct {
	mu        sync.Mutex
	issue     *v1.Issue
	databases map[string]*WarehouseDatabase
}

// Refuse makes every load and every check answer issue, as a server does that is away or takes the password
// no more, until it is given nil.
func (w *Warehouse) Refuse(issue *v1.Issue) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.issue = issue
}

// Database is the database of that name, which is empty at first.
func (w *Warehouse) Database(name string) *WarehouseDatabase {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.databases == nil {
		w.databases = map[string]*WarehouseDatabase{}
	}
	if w.databases[name] == nil {
		w.databases[name] = &WarehouseDatabase{
			name: name, tables: map[string]*warehouseTable{}, views: map[string]*warehouseView{}, failing: map[string]*v1.Issue{}, losing: map[string]bool{}, held: map[string]chan struct{}{},
		}
	}
	return w.databases[name]
}

func (w *Warehouse) Provider() integrations.Provider {
	return integrations.Provider{Manifest: w.Manifest(), Connection: w, WarehouseFeed: w}
}

func (*Warehouse) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: WarehouseID, DisplayName: "Example Warehouse", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Categories:        []*v1.Category{integrations.CategoryDatabase()},
		Capabilities:      []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED},
		AccountSchemaJson: `{"type":"object","additionalProperties":false,"x-identity":["database"],"required":["database","password"],"properties":{"database":{"type":"string","title":"Database","minLength":1},"password":{"type":"string","title":"Password","minLength":1,"writeOnly":true}}}`,
	}
}

// open is the database of an account, or why it cannot be used.
func (w *Warehouse) open(credentials map[string]string) (*WarehouseDatabase, *v1.Issue) {
	w.mu.Lock()
	issue := w.issue
	w.mu.Unlock()
	if issue != nil {
		return nil, issue
	}
	if credentials["database"] == "" || credentials["password"] != warehousePassword {
		return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	}
	return w.Database(credentials["database"]), nil
}

func (w *Warehouse) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	database, issue := w.open(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		access := v1.CheckState_CHECK_STATE_UNKNOWN
		if issue.GetKind() == v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			access = v1.CheckState_CHECK_STATE_UNAVAILABLE
		}
		return &v1.CheckConnectionResponse{Access: access, Issue: issue}, nil
	}
	response := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: database.name}
	if feed := req.GetWarehouseFeed(); feed != "" {
		check := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
		if check.ForeignTables = database.foreign(feed); len(check.GetForeignTables()) != 0 {
			check.Availability, check.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		}
		response.Features = []*v1.FeatureCheck{check}
	}
	return response, nil
}

func (w *Warehouse) LoadWarehouseTable(
	ctx context.Context, target *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList,
) (*v1.LoadWarehouseTableResponse, error) {
	refused := func(issue *v1.Issue) (*v1.LoadWarehouseTableResponse, error) {
		return &v1.LoadWarehouseTableResponse{Issue: issue}, nil
	}
	database, issue := w.reach(target)
	if issue != nil {
		return refused(issue)
	}
	table := target.GetTable()
	held, refusal := database.prepare(target)
	if refusal != nil {
		return refusal, nil
	}
	for removal, err := range removals {
		if err != nil {
			return nil, err
		}
		if err := database.statement(ctx, table.GetName(), func() error { return database.remove(held, table, removal) }); err != nil {
			return nil, err
		}
	}
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		values, err := warehouse.Values(table, row)
		if err != nil {
			return nil, err
		}
		if err := database.statement(ctx, table.GetName(), func() error { return database.put(held, table, values) }); err != nil {
			return nil, err
		}
	}
	if target.GetReload().GetLast() {
		if err := database.fill(held); err != nil {
			return nil, err
		}
	}
	if database.loses(table.GetName()) {
		return nil, errAnswerLost
	}
	return &v1.LoadWarehouseTableResponse{}, nil
}

func (w *Warehouse) SwapWarehouseTable(ctx context.Context, target *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	database, issue := w.reach(target)
	if issue != nil {
		return &v1.SwapWarehouseTableResponse{Issue: issue}, nil
	}
	name := target.GetTable().GetName()
	var response *v1.SwapWarehouseTableResponse
	if err := database.statement(ctx, name, func() error {
		response = database.swap(target)
		return nil
	}); err != nil {
		return nil, err
	}
	if response.GetIssue() == nil && database.loses(name) {
		return nil, errAnswerLost
	}
	return response, nil
}

// reach is the database of target, or why a load or a swap of its table cannot be carried out there.
func (w *Warehouse) reach(target *v1.WarehouseTableTarget) (*WarehouseDatabase, *v1.Issue) {
	database, issue := w.open(target.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return nil, issue
	}
	if issue := database.failure(target.GetTable().GetName()); issue != nil {
		return nil, issue
	}
	for _, column := range target.GetTable().GetColumns() {
		if !warehouseHolds(column.GetType()) {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
		}
	}
	for _, view := range target.GetViews() {
		for _, property := range view.GetProperties() {
			if !warehouseHolds(property.GetType()) {
				return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
			}
		}
	}
	return database, nil
}

// warehouseHolds tells whether a table or a view in memory has a place for a type. One added to the contract is
// refused until it is named here.
func warehouseHolds(kind v1.WarehouseType) bool {
	switch kind {
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN,
		v1.WarehouseType_WAREHOUSE_TYPE_TIME, v1.WarehouseType_WAREHOUSE_TYPE_DATE, v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL,
		v1.WarehouseType_WAREHOUSE_TYPE_JSON, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST, v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST,
		v1.WarehouseType_WAREHOUSE_TYPE_NUMBER:
		return true
	default:
		return false
	}
}

// WarehouseDatabase is one database of a Warehouse, as its owner sees it.
type WarehouseDatabase struct {
	name    string
	mu      sync.Mutex
	tables  map[string]*warehouseTable
	views   map[string]*warehouseView
	failing map[string]*v1.Issue
	losing  map[string]bool
	held    map[string]chan struct{}
}

type warehouseTable struct {
	// feed is the mark, empty on a table of somebody else's.
	feed string
	// reload is the load anew that made the table, empty when none did, and full tells that its last part is in.
	reload  string
	full    bool
	columns []string
	rows    map[int64]map[string]any
}

// Connection is a load's target with the account of the database and without a feed and a table.
func (d *WarehouseDatabase) Connection() *v1.WarehouseTableTarget {
	return &v1.WarehouseTableTarget{
		Account: &v1.Account{ProviderId: WarehouseID, SettingsVersion: 1, Access: integrations.ByCredentials(map[string]string{"database": d.name, "password": warehousePassword})},
	}
}

// Tables are the names of the tables and the views that stand, in order.
func (d *WarehouseDatabase) Tables() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(func(yield func(string) bool) {
		for name := range d.tables {
			if !yield(name) {
				return
			}
		}
		for name := range d.views {
			if !yield(name) {
				return
			}
		}
	})
}

// Rows are those of a table or a view by their id, each with a value for every column, as
// warehouse.Values gives it, and a float64 for a double. There are none when neither stands.
func (d *WarehouseDatabase) Rows(table string) []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rowsOf(table)
}

// rowsOf runs with d.mu held.
func (d *WarehouseDatabase) rowsOf(table string) []map[string]any {
	if view := d.views[table]; view != nil {
		return view.read(d.rowsOf(view.over))
	}
	held := d.tables[table]
	if held == nil {
		return nil
	}
	rows := make([]map[string]any, 0, len(held.rows))
	for _, id := range slices.Sorted(maps.Keys(held.rows)) {
		row := make(map[string]any, len(held.columns))
		for _, column := range held.columns {
			row[column] = held.rows[id][column]
		}
		rows = append(rows, row)
	}
	return rows
}

// MakeTable makes a table of somebody else's, in place of what has the name: a column `id` and one row, in
// which it is 7.
func (d *WarehouseDatabase) MakeTable(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.views, name)
	d.tables[name] = &warehouseTable{columns: []string{"id"}, rows: map[int64]map[string]any{7: {"id": int64(7)}}}
}

// MakeView makes a view of somebody else's, in place of what has the name: the column `id` of every row that a
// table or a view holds at the time.
func (d *WarehouseDatabase) MakeView(name, table string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.tables, name)
	d.views[name] = &warehouseView{over: table, made: &v1.WarehouseView{Columns: []string{"id"}}}
}

// Drop deletes a table or a view as its owner does. A view over a deleted table shows nothing until there is one
// again.
func (d *WarehouseDatabase) Drop(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.tables, name)
	delete(d.views, name)
}

// Fail makes every load and every swap of one table answer issue, and leaves the others alone, until it is given nil.
func (d *WarehouseDatabase) Fail(table string, issue *v1.Issue) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failing[table] = issue
}

// LoseAnswer carries the next load or swap of a table out to its end and gives the caller an error for it.
func (d *WarehouseDatabase) LoseAnswer(table string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.losing[table] = true
}

// Hold makes a swap of a table and the removals and the rows of a load wait at the server until release. One that waits ends undone
// at the deadline of its call and not before: when the caller gave the call up, it is still carried out by a
// release that comes sooner.
func (d *WarehouseDatabase) Hold(table string) (release func()) {
	hold := make(chan struct{})
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held[table] = hold
	return sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.held[table] == hold {
			delete(d.held, table)
		}
		close(hold)
	})
}

// statement runs one removal or one row of a load, or a swap, with d.mu held.
func (d *WarehouseDatabase) statement(ctx context.Context, table string, run func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	hold := d.held[table]
	if hold == nil {
		defer d.mu.Unlock()
		return run()
	}
	d.mu.Unlock()
	deadline, bounded := ctx.Deadline()
	if !bounded {
		deadline = time.Now().Add(integrations.MaxCallDuration)
	}
	limit := time.NewTimer(time.Until(deadline))
	done := make(chan error, 1)
	go func() {
		defer limit.Stop()
		select {
		case <-hold:
			d.mu.Lock()
			defer d.mu.Unlock()
			done <- run()
		case <-limit.C:
		}
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// foreign are the names of the feed's tables that somebody else's have.
func (d *WarehouseDatabase) foreign(feed string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var names []string
	for _, table := range warehouse.Tables() {
		if d.taken(feed, table.GetName()) {
			names = append(names, table.GetName())
		}
	}
	return names
}

// taken tells whether something that is not a table of the feed has the name of one, or of the table a load
// anew fills beside it. It runs with d.mu held.
func (d *WarehouseDatabase) taken(feed, table string) bool {
	for _, name := range []string{table, table + reloadedSuffix} {
		if held := d.tables[name]; (held != nil && held.feed != feed) || d.views[name] != nil {
			return true
		}
	}
	return false
}

// foreignViews are the names of views that something else has. It runs with d.mu held.
func (d *WarehouseDatabase) foreignViews(feed string, views []*v1.WarehouseView) []string {
	var names []string
	for _, view := range views {
		held := d.views[view.GetName()]
		if d.tables[view.GetName()] != nil || (held != nil && held.feed != feed) {
			names = append(names, view.GetName())
		}
	}
	return names
}

func (d *WarehouseDatabase) failure(table string) *v1.Issue {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.failing[table]
}

func (d *WarehouseDatabase) loses(table string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	losing := d.losing[table]
	delete(d.losing, table)
	return losing
}

// prepare is the table a load goes to: the present one, or the one beside it for a part of a load anew. It makes
// that table and the views or changes them to their descriptions. When it answers the load instead, it has
// changed nothing.
func (d *WarehouseDatabase) prepare(target *v1.WarehouseTableTarget) (*warehouseTable, *v1.LoadWarehouseTableResponse) {
	d.mu.Lock()
	defer d.mu.Unlock()
	feed, table, reload := target.GetFeed(), target.GetTable(), target.GetReload()
	foreignTable, foreignViews := d.taken(feed, table.GetName()), d.foreignViews(feed, target.GetViews())
	if foreignTable || len(foreignViews) != 0 {
		return nil, &v1.LoadWarehouseTableResponse{
			ForeignTable: foreignTable, ForeignViews: foreignViews, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		}
	}
	name, beside := table.GetName(), table.GetName()+reloadedSuffix
	if target.GetContinues() && d.tables[name] == nil {
		return nil, &v1.LoadWarehouseTableResponse{MissingTable: true, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}}
	}
	if reload != nil {
		name = beside
		if held := d.tables[beside]; !reload.GetFirst() && (held == nil || held.reload != reload.GetName()) {
			return nil, &v1.LoadWarehouseTableResponse{IncompleteReload: true, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}}
		}
	}
	if reload == nil || reload.GetFirst() {
		delete(d.tables, beside)
	}
	held := d.tables[name]
	if held == nil {
		held = &warehouseTable{feed: feed, reload: reload.GetName(), rows: map[int64]map[string]any{}}
		d.tables[name] = held
	}
	held.extend(table)
	d.show(target)
	return held, nil
}

// fill marks a table loaded anew as full.
func (d *WarehouseDatabase) fill(held *warehouseTable) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.stands(held) {
		return errTableGone
	}
	held.full = true
	return nil
}

// stands tells whether nobody dropped a table since. It runs with d.mu held.
func (d *WarehouseDatabase) stands(held *warehouseTable) bool {
	for _, table := range d.tables {
		if table == held {
			return true
		}
	}
	return false
}

// swap runs with d.mu held.
func (d *WarehouseDatabase) swap(target *v1.WarehouseTableTarget) *v1.SwapWarehouseTableResponse {
	feed, name, reload := target.GetFeed(), target.GetTable().GetName(), target.GetReload().GetName()
	foreignTable, foreignViews := d.taken(feed, name), d.foreignViews(feed, target.GetViews())
	if foreignTable || len(foreignViews) != 0 {
		return &v1.SwapWarehouseTableResponse{
			ForeignTable: foreignTable, ForeignViews: foreignViews, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		}
	}
	// The present table came from this load when the swap is asked for again.
	if present := d.tables[name]; present == nil || present.reload != reload {
		full := d.tables[name+reloadedSuffix]
		if full == nil || full.reload != reload || !full.full {
			return &v1.SwapWarehouseTableResponse{IncompleteReload: true, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}}
		}
		d.tables[name] = full
		delete(d.tables, name+reloadedSuffix)
	}
	d.show(target)
	return &v1.SwapWarehouseTableResponse{}
}

func (t *warehouseTable) extend(table *v1.WarehouseTable) {
	for _, column := range table.GetColumns() {
		if !slices.Contains(t.columns, column.GetName()) {
			t.columns = append(t.columns, column.GetName())
		}
	}
}

// show makes the views or changes them to their descriptions. It runs with d.mu held.
func (d *WarehouseDatabase) show(target *v1.WarehouseTableTarget) {
	for _, view := range target.GetViews() {
		d.views[view.GetName()] = &warehouseView{feed: target.GetFeed(), over: target.GetTable().GetName(), made: proto.CloneOf(view)}
	}
}

// remove runs with d.mu held.
func (d *WarehouseDatabase) remove(held *warehouseTable, table *v1.WarehouseTable, removal *v1.WarehouseRemoval) error {
	if !d.stands(held) {
		return errTableGone
	}
	if id := removal.GetRowId(); id != 0 {
		delete(held.rows, id)
		return nil
	}
	maps.DeleteFunc(held.rows, func(_ int64, row map[string]any) bool {
		return row[table.GetContactColumn()] == removal.GetContactId()
	})
	return nil
}

// put keeps the newer of two versions of a row. One that is sent again takes its own place. It runs with
// d.mu held.
func (d *WarehouseDatabase) put(held *warehouseTable, table *v1.WarehouseTable, values []any) error {
	if !d.stands(held) {
		return errTableGone
	}
	row := make(map[string]any, len(values))
	for i, column := range table.GetColumns() {
		row[column.GetName()] = values[i]
	}
	id, version := row[table.GetKeyColumn()].(int64), row[table.GetVersionColumn()].(int64)
	if before, stands := held.rows[id]; stands && before[table.GetVersionColumn()].(int64) > version {
		return nil
	}
	held.rows[id] = row
	return nil
}
