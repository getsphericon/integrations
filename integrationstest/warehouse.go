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
)

// WarehouseID names the Warehouse provider.
const WarehouseID = "fixture-warehouse"

const warehousePassword = "fixture-warehouse-password"

// errTableGone ends a load whose table was dropped under it.
var errTableGone = errors.New("the fixture's table was dropped")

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
			name: name, tables: map[string]*warehouseTable{}, failing: map[string]*v1.Issue{}, losing: map[string]bool{}, held: map[string]chan struct{}{},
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
	database, issue := w.open(req.GetCredentials())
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
	database, issue := w.open(target.GetCredentials())
	if issue != nil {
		return refused(issue)
	}
	table := target.GetTable()
	if issue := database.failure(table.GetName()); issue != nil {
		return refused(issue)
	}
	for _, column := range table.GetColumns() {
		if !warehouseHolds(column.GetType()) {
			return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})
		}
	}
	if !database.extend(target.GetFeed(), table) {
		return &v1.LoadWarehouseTableResponse{ForeignTable: true, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	for removal, err := range removals {
		if err != nil {
			return nil, err
		}
		if err := database.statement(ctx, table.GetName(), func() error { return database.remove(table, removal) }); err != nil {
			return nil, err
		}
	}
	for row, err := range rows {
		if err != nil {
			return nil, err
		}
		values, err := integrations.WarehouseValues(table, row)
		if err != nil {
			return nil, err
		}
		if err := database.statement(ctx, table.GetName(), func() error { return database.put(table, values) }); err != nil {
			return nil, err
		}
	}
	if database.loses(table.GetName()) {
		return nil, errors.New("the fixture lost the answer")
	}
	return &v1.LoadWarehouseTableResponse{}, nil
}

// warehouseHolds tells whether a table in memory has a place for a type. One added to the contract is
// refused until it is named here.
func warehouseHolds(kind v1.WarehouseType) bool {
	switch kind {
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER, v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN,
		v1.WarehouseType_WAREHOUSE_TYPE_TIME, v1.WarehouseType_WAREHOUSE_TYPE_DATE, v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL,
		v1.WarehouseType_WAREHOUSE_TYPE_JSON, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST, v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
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
	failing map[string]*v1.Issue
	losing  map[string]bool
	held    map[string]chan struct{}
}

type warehouseTable struct {
	// feed is the mark, empty on a table of somebody else's.
	feed    string
	columns []string
	rows    map[int64]map[string]any
}

// Connection is a load's target with the account of the database and without a feed and a table.
func (d *WarehouseDatabase) Connection() *v1.WarehouseTableTarget {
	return &v1.WarehouseTableTarget{
		ProviderId: WarehouseID, SettingsVersion: 1, Credentials: map[string]string{"database": d.name, "password": warehousePassword},
	}
}

// Tables are the names of the tables that stand, in order.
func (d *WarehouseDatabase) Tables() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.tables))
}

// Rows are those of a table by their id, each with a value for every column, as integrations.WarehouseValues
// gives it. There are none when no such table stands.
func (d *WarehouseDatabase) Rows(table string) []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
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

// MakeTable makes a table of somebody else's, in place of one that has the name: a column `id` and one row,
// in which it is 7.
func (d *WarehouseDatabase) MakeTable(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tables[name] = &warehouseTable{columns: []string{"id"}, rows: map[int64]map[string]any{7: {"id": int64(7)}}}
}

// Drop deletes a table as its owner does.
func (d *WarehouseDatabase) Drop(table string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.tables, table)
}

// Fail makes every load of one table answer issue, and leaves the others alone, until it is given nil.
func (d *WarehouseDatabase) Fail(table string, issue *v1.Issue) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failing[table] = issue
}

// LoseAnswer carries the next load of a table out to its end and gives the caller an error for it.
func (d *WarehouseDatabase) LoseAnswer(table string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.losing[table] = true
}

// Hold makes the removals and the rows of a load wait at the server until release. One that waits ends undone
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

// statement runs one removal or one row of a load with d.mu held.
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
	for _, table := range integrations.WarehouseTables() {
		if held := d.tables[table.GetName()]; held != nil && held.feed != feed {
			names = append(names, table.GetName())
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

// extend makes the table or adds the columns it lacks. It is false for a table that is not the feed's.
func (d *WarehouseDatabase) extend(feed string, table *v1.WarehouseTable) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	held := d.tables[table.GetName()]
	if held == nil {
		held = &warehouseTable{feed: feed, rows: map[int64]map[string]any{}}
		d.tables[table.GetName()] = held
	}
	if held.feed != feed {
		return false
	}
	for _, column := range table.GetColumns() {
		if !slices.Contains(held.columns, column.GetName()) {
			held.columns = append(held.columns, column.GetName())
		}
	}
	return true
}

// remove runs with d.mu held.
func (d *WarehouseDatabase) remove(table *v1.WarehouseTable, removal *v1.WarehouseRemoval) error {
	held := d.tables[table.GetName()]
	if held == nil {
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
func (d *WarehouseDatabase) put(table *v1.WarehouseTable, values []any) error {
	held := d.tables[table.GetName()]
	if held == nil {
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
