package integrationstest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math/big"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestedDatabase is an empty database that WarehouseSuite loads and looks into past the adapter. An adapter's
// tests write one for their database. What goes wrong in it fails the test it was opened for.
type TestedDatabase interface {
	// Connection is a load's target with the provider, the settings version and the account, and without a
	// feed and a table.
	Connection() *v1.WarehouseTableTarget
	// Tables are the names of every table that stands, in order.
	Tables() []string
	// Rows are the rows of a table by their id as a query finds them that counts none twice, each with a
	// value for every column of the types integrations.WarehouseValues names.
	Rows(table string) []map[string]any
	// MakeTable makes a table of somebody else's: an integer column `id` and one row, in which it is 7.
	MakeTable(name string)
	// Hold makes the statements that change the rows of a table wait at the server until release, or until the
	// limit that the adapter gave them ends them, as a lock or a busy server does.
	Hold(table string) (release func())
}

// WarehouseSuite holds an adapter to the promises of a Warehouse feed, embedded and over gRPC. It asks open
// for a database of its own for each check.
func WarehouseSuite(t *testing.T, provider integrations.Provider, open func(testing.TB) TestedDatabase) {
	t.Helper()
	for _, check := range warehouseChecks {
		for _, mode := range []string{"embedded", "remote"} {
			t.Run(check.name+"/"+mode, func(t *testing.T) {
				registry := integrations.NewRegistry()
				if err := registry.Register(provider); err != nil {
					t.Fatal(err)
				}
				var executor integrations.Executor = registry
				if mode == "remote" {
					executor = Remote(t, registry)
				}
				check.run(t, feedOf{executor: executor, database: open(t), name: "example-feed"})
			})
		}
	}
}

type warehouseCheck struct {
	name string
	run  func(testing.TB, feedOf)
}

var warehouseChecks = []warehouseCheck{
	{"every table takes a row with all its columns and one with the fewest", checkEveryColumn},
	{"an empty table is made", checkEmptyTable},
	{"many rows arrive once each", checkManyRows},
	{"a load sent again changes nothing", checkSentAgain},
	{"the newer version of a row wins in either order", checkNewerVersion},
	{"a removal by id takes every version of the row", checkRemovalByID},
	{"a removal by Contact takes every row of the person", checkRemovalByContact},
	{"a table gains a column", checkAddedColumn},
	{"the tables of others stay as they were", checkOtherTables},
	{"a table without a mark is refused", checkUnmarkedTable},
	{"a table of another feed is refused", checkTableOfAnotherFeed},
	{"the check of a connection leaves nothing behind", checkConnectionCheck},
	{"an error of the caller ends the load and comes back", checkCallersError},
	{"nothing of a call is written past its deadline", checkDeadline},
}

// feedOf is one feed that writes to a database.
type feedOf struct {
	executor integrations.Executor
	database TestedDatabase
	name     string
}

func (f feedOf) target(table *v1.WarehouseTable) *v1.WarehouseTableTarget {
	target := f.database.Connection()
	target.Feed, target.Table = f.name, table
	return target
}

// load sends a load that has to succeed.
func (f feedOf) load(t testing.TB, table *v1.WarehouseTable, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	response, err := f.executor.LoadWarehouseTable(t.Context(), f.target(table), each(removals), each(rows))
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a load of %s answers %v, %v", table.GetName(), response, err)
	}
}

// refused sends a load of one row that has to be refused for a table that is not the feed's.
func (f feedOf) refused(t testing.TB, table *v1.WarehouseTable, row *v1.WarehouseRow) {
	t.Helper()
	response, err := f.executor.LoadWarehouseTable(t.Context(), f.target(table), nil, each([]*v1.WarehouseRow{row}))
	if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || !response.GetForeignTable() {
		t.Errorf("a load of a foreign %s answers %v, %v", table.GetName(), response, err)
	}
}

// check asks what the connection check says of the feed, and wants it to name exactly the foreign tables.
func (f feedOf) check(t testing.TB, foreign ...string) {
	t.Helper()
	account := f.database.Connection()
	response, err := f.executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		ProviderId: account.GetProviderId(), SettingsVersion: account.GetSettingsVersion(), Credentials: account.GetCredentials(), Oauth: account.GetOauth(),
		WarehouseFeed: f.name,
	})
	if err != nil || response.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || response.GetIssue() != nil {
		t.Fatalf("the check answers %v, %v", response, err)
	}
	want := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
	if len(foreign) != 0 {
		want.Availability, want.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		want.ForeignTables = foreign
	}
	at := slices.IndexFunc(response.GetFeatures(), func(feature *v1.FeatureCheck) bool { return feature.GetCapability() == want.GetCapability() })
	if at < 0 || !proto.Equal(response.GetFeatures()[at], want) {
		t.Errorf("the check says %v of the feed, want %v", response.GetFeatures(), want)
	}
}

// holds wants the table to hold rows of these values and no other. A row names the columns it is about.
func (f feedOf) holds(t testing.TB, table *v1.WarehouseTable, want ...map[string]any) {
	t.Helper()
	got := f.database.Rows(table.GetName())
	if len(got) != len(want) {
		t.Errorf("%s holds %d rows, want %d: %v", table.GetName(), len(got), len(want), got)
		return
	}
	for i, row := range want {
		for _, column := range table.GetColumns() {
			value, named := row[column.GetName()]
			if !named {
				continue
			}
			if held, there := got[i][column.GetName()]; !there || !sameWarehouseValue(column.GetType(), held, value) {
				t.Errorf("%s.%s of row %d is %#v, want %#v", table.GetName(), column.GetName(), i, held, value)
			}
		}
	}
}

// sameWarehouseValue compares two values as their type means them: a database may write a decimal with more
// zeros, and an object with other spaces and its keys in another order.
func sameWarehouseValue(kind v1.WarehouseType, got, want any) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	if reflect.TypeOf(got) != reflect.TypeOf(want) {
		return false
	}
	switch want := want.(type) {
	case time.Time:
		return got.(time.Time).Equal(want)
	case json.RawMessage:
		return sameJSON(got.(json.RawMessage), want)
	case []json.RawMessage:
		return slices.EqualFunc(got.([]json.RawMessage), want, sameJSON)
	case []int64:
		return slices.Equal(got.([]int64), want)
	case string:
		if kind != v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL {
			return got == want
		}
		a, readable := new(big.Rat).SetString(got.(string))
		b, _ := new(big.Rat).SetString(want)
		return readable && a.Cmp(b) == 0
	default:
		return got == want
	}
}

func sameJSON(got, want json.RawMessage) bool {
	var a, b any
	return json.Unmarshal(got, &a) == nil && json.Unmarshal(want, &b) == nil && reflect.DeepEqual(a, b)
}

func each[Item any](items []Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// brokenAfter yields items and then end.
func brokenAfter[Item any](items []Item, end error) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
		var none Item
		yield(none, end)
	}
}

func warehouseTableNamed(t testing.TB, name string) *v1.WarehouseTable {
	t.Helper()
	for _, table := range integrations.WarehouseTables() {
		if table.GetName() == name {
			return table
		}
	}
	t.Fatalf("the contract has no table %s", name)
	return nil
}

func byRow(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_RowId{RowId: id}}
}

func byContact(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_ContactId{ContactId: id}}
}

var (
	// sampleTime has microseconds, which a double or a column of milliseconds would lose.
	sampleTime = time.Date(2026, time.March, 4, 5, 6, 7, 123457000, time.UTC)
	sampleDate = time.Date(1948, time.February, 29, 0, 0, 0, 0, time.UTC)
)

const (
	// sampleDecimal has every digit the contract allows.
	sampleDecimal = "-12345678901234567890123456789.123456789"
	// sampleInteger is past what a double holds exactly.
	sampleInteger = int64(9007199254740993)
	sampleJSON    = `{"plan":"pro","seats":3,"share":0.25,"trial":false,"都市":"Αθήνα","device":{"type":"phone"},"labels":["a","b"]}`
	sampleName    = "Χειμερινή προσφορά 冬 “-50%” 'x' \\ ❄️"
)

func eventRow(id, version int64, action string, contact *int64) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: &v1.WarehouseEvent{
		Id: id, Version: version, Action: action, OccurredAt: timestamppb.New(sampleTime), ContactId: contact, Properties: "{}",
	}}}
}

func tagRow(id, version int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: id, Version: version, Name: name}}}
}

// warehouseSample is a row of a table and what the table then holds.
type warehouseSample struct {
	row  *v1.WarehouseRow
	want map[string]any
}

// warehouseSamples are two rows of each table: one with something in every column, and one with nothing in
// those that can be empty.
var warehouseSamples = map[string][2]warehouseSample{
	"events": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: &v1.WarehouseEvent{
			Id: 1, Version: sampleInteger, Action: "message.clicked", OccurredAt: timestamppb.New(sampleTime), ContactId: proto.Int64(sampleInteger),
			BroadcastId: proto.Int64(20), AutomationId: proto.Int64(30), Channel: proto.String("email"), Machine: true, Properties: sampleJSON,
		}}}, map[string]any{
			"id": int64(1), "version": sampleInteger, "action": "message.clicked", "occurred_at": sampleTime, "contact_id": sampleInteger,
			"broadcast_id": int64(20), "automation_id": int64(30), "channel": "email", "machine": true, "properties": json.RawMessage(sampleJSON),
		}},
		{eventRow(2, 0, "Παραγγελία", nil), map[string]any{
			"id": int64(2), "version": int64(0), "action": "Παραγγελία", "occurred_at": sampleTime, "contact_id": nil,
			"broadcast_id": nil, "automation_id": nil, "channel": nil, "machine": false, "properties": json.RawMessage(`{}`),
		}},
	},
	"contacts": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: &v1.WarehouseContact{
			Id: 1, Version: 5, CreatedAt: timestamppb.New(sampleTime), SubjectId: proto.String("user-1"), Email: proto.String("ann@example.com"),
			Phone: proto.String("+15005550006"), FirstName: proto.String("Άννα"), LastName: proto.String("O'Neil"), TimeZone: proto.String("Europe/Athens"),
			Country: proto.String("GR"), Locale: proto.String("el-GR"), Birthday: proto.String("1948-02-29"), City: proto.String("Αθήνα"),
			Avatar: proto.String("https://example.com/ann.png"), Source: "api", CustomFields: sampleJSON, TagIds: []int64{sampleInteger, 7},
		}}}, map[string]any{
			"id": int64(1), "version": int64(5), "created_at": sampleTime, "subject_id": "user-1", "email": "ann@example.com",
			"phone": "+15005550006", "first_name": "Άννα", "last_name": "O'Neil", "time_zone": "Europe/Athens",
			"country": "GR", "locale": "el-GR", "birthday": sampleDate, "city": "Αθήνα",
			"avatar": "https://example.com/ann.png", "source": "api", "custom_fields": json.RawMessage(sampleJSON), "tag_ids": []int64{sampleInteger, 7},
		}},
		{contactRow(2, 5), map[string]any{
			"id": int64(2), "version": int64(5), "created_at": sampleTime, "subject_id": nil, "email": nil,
			"phone": nil, "first_name": nil, "last_name": nil, "time_zone": nil,
			"country": nil, "locale": nil, "birthday": nil, "city": nil,
			"avatar": nil, "source": "import", "custom_fields": json.RawMessage(`{}`), "tag_ids": []int64{},
		}},
	},
	"orders": {
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{
			Id: 1, Version: 5, ExternalId: "№ 1001", ContactId: proto.Int64(10), Currency: "EUR", Lines: []string{sampleJSON, `{"sku":"b"}`},
			BroadcastId: proto.Int64(20), AutomationId: proto.Int64(30), CreditedChannel: proto.String("sms"), CreditedClickAt: timestamppb.New(sampleTime),
		}}}, map[string]any{
			"id": int64(1), "version": int64(5), "external_id": "№ 1001", "contact_id": int64(10), "currency": "EUR",
			"lines":        []json.RawMessage{json.RawMessage(sampleJSON), json.RawMessage(`{"sku":"b"}`)},
			"broadcast_id": int64(20), "automation_id": int64(30), "credited_channel": "sms", "credited_click_at": sampleTime,
		}},
		{&v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{Id: 2, Version: 5, ExternalId: "1002", Currency: "JPY"}}}, map[string]any{
			"id": int64(2), "version": int64(5), "external_id": "1002", "contact_id": nil, "currency": "JPY", "lines": []json.RawMessage{},
			"broadcast_id": nil, "automation_id": nil, "credited_channel": nil, "credited_click_at": nil,
		}},
	},
	"order_movements": {
		{movementRow(1, sampleDecimal), map[string]any{
			"id": int64(1), "version": int64(5), "order_id": int64(1), "kind": "refunded", "currency": "EUR", "amount": sampleDecimal, "occurred_at": sampleTime,
		}},
		{movementRow(2, "0.1"), map[string]any{
			"id": int64(2), "version": int64(5), "order_id": int64(1), "kind": "refunded", "currency": "EUR", "amount": "0.1", "occurred_at": sampleTime,
		}},
	},
	"broadcasts": {
		{broadcastRow(1, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{broadcastRow(2, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
	"automations": {
		{automationRow(1, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{automationRow(2, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
	"tags": {
		{tagRow(1, 5, sampleName), map[string]any{"id": int64(1), "version": int64(5), "name": sampleName}},
		{tagRow(2, 5, ""), map[string]any{"id": int64(2), "version": int64(5), "name": ""}},
	},
}

func contactRow(id, version int64) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: &v1.WarehouseContact{
		Id: id, Version: version, CreatedAt: timestamppb.New(sampleTime), Source: "import", CustomFields: "{}",
	}}}
}

func movementRow(id int64, amount string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: &v1.WarehouseOrderMovement{
		Id: id, Version: 5, OrderId: 1, Kind: "refunded", Currency: "EUR", Amount: amount, OccurredAt: timestamppb.New(sampleTime),
	}}}
}

func broadcastRow(id int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Broadcast{Broadcast: &v1.WarehouseBroadcast{Id: id, Version: 5, Name: name}}}
}

func automationRow(id int64, name string) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Automation{Automation: &v1.WarehouseAutomation{Id: id, Version: 5, Name: name}}}
}

// checkEveryColumn fails for a type of the contract that the adapter has no type of its database for: the
// tables have a column of each.
func checkEveryColumn(t testing.TB, feed feedOf) {
	for _, table := range integrations.WarehouseTables() {
		samples, there := warehouseSamples[table.GetName()]
		if !there {
			t.Fatalf("the suite has no rows of %s", table.GetName())
		}
		for _, column := range table.GetColumns() {
			if samples[0].want[column.GetName()] == nil {
				t.Errorf("the suite has no value for %s.%s", table.GetName(), column.GetName())
			}
		}
		feed.load(t, table, nil, samples[0].row, samples[1].row)
		feed.holds(t, table, samples[0].want, samples[1].want)
	}
}

func checkEmptyTable(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil)
	feed.holds(t, tags)
	if got := feed.database.Tables(); !slices.Equal(got, []string{"tags"}) {
		t.Errorf("the database has the tables %v, want tags", got)
	}
	// Loaded again, it is still the feed's own.
	feed.load(t, tags, nil)
}

func checkManyRows(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	var rows []*v1.WarehouseRow
	var want []map[string]any
	// More than two messages of the stream.
	for id := range int64(2500) {
		name := fmt.Sprintf("tag %d", id+1)
		rows, want = append(rows, tagRow(id+1, 1, name)), append(want, map[string]any{"id": id + 1, "name": name})
	}
	feed.load(t, tags, nil, rows...)
	feed.holds(t, tags, want...)
}

func checkSentAgain(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	removals := []*v1.WarehouseRemoval{byRow(3)}
	rows := []*v1.WarehouseRow{eventRow(1, 5, "a", proto.Int64(10)), eventRow(2, 5, "b", nil)}
	for range 3 {
		feed.load(t, events, removals, rows...)
		feed.holds(t, events,
			map[string]any{"id": int64(1), "version": int64(5), "action": "a", "contact_id": int64(10)},
			map[string]any{"id": int64(2), "version": int64(5), "action": "b", "contact_id": nil})
	}
}

func checkNewerVersion(t testing.TB, feed feedOf) {
	tags := warehouseTableNamed(t, "tags")
	// In loads of their own, and then in one.
	feed.load(t, tags, nil, tagRow(1, 5, "old"), tagRow(2, 6, "new"))
	feed.load(t, tags, nil, tagRow(1, 6, "new"), tagRow(2, 5, "old"))
	feed.load(t, tags, nil, tagRow(3, 5, "old"), tagRow(3, 6, "new"), tagRow(4, 6, "new"), tagRow(4, 5, "old"))
	var want []map[string]any
	for id := range int64(4) {
		want = append(want, map[string]any{"id": id + 1, "version": int64(6), "name": "new"})
	}
	feed.holds(t, tags, want...)
}

func checkRemovalByID(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil, eventRow(1, 5, "a", nil), eventRow(2, 5, "b", nil))
	feed.load(t, events, nil, eventRow(1, 6, "a", proto.Int64(10)))
	// A row that was never there is no failure.
	feed.load(t, events, []*v1.WarehouseRemoval{byRow(1), byRow(99)})
	feed.holds(t, events, map[string]any{"id": int64(2), "action": "b"})
}

func checkRemovalByContact(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil,
		eventRow(1, 5, "a", proto.Int64(10)), eventRow(2, 5, "b", proto.Int64(10)), eventRow(3, 5, "c", proto.Int64(11)), eventRow(4, 5, "d", nil))
	// An Event that outlives the person arrives without them in the same load.
	feed.load(t, events, []*v1.WarehouseRemoval{byContact(10)}, eventRow(1, 6, "a", nil))
	feed.holds(t, events,
		map[string]any{"id": int64(1), "version": int64(6), "contact_id": nil},
		map[string]any{"id": int64(3), "contact_id": int64(11)},
		map[string]any{"id": int64(4), "contact_id": nil})

	// The person's own row carries their id as its key.
	contacts := warehouseTableNamed(t, "contacts")
	feed.load(t, contacts, nil, contactRow(10, 5), contactRow(11, 5))
	feed.load(t, contacts, []*v1.WarehouseRemoval{byContact(10)})
	feed.holds(t, contacts, map[string]any{"id": int64(11)})

	tags := warehouseTableNamed(t, "tags")
	feed.load(t, tags, nil, tagRow(10, 5, "vip"))
	feed.load(t, tags, []*v1.WarehouseRemoval{byContact(10)})
	feed.holds(t, tags, map[string]any{"id": int64(10), "name": "vip"})
}

func checkAddedColumn(t testing.TB, feed feedOf) {
	contacts := warehouseTableNamed(t, "contacts")
	before := proto.CloneOf(contacts)
	before.Columns = slices.DeleteFunc(before.GetColumns(), func(column *v1.WarehouseColumn) bool {
		return column.GetName() == "city" || column.GetName() == "birthday"
	})
	samples := warehouseSamples["contacts"]
	first := proto.CloneOf(samples[0].row)
	first.GetContact().Id = 3
	feed.load(t, before, nil, first)
	feed.load(t, contacts, nil, samples[0].row)
	feed.holds(t, contacts, samples[0].want, map[string]any{"id": int64(3), "email": "ann@example.com", "city": nil, "birthday": nil})
}

func checkOtherTables(t testing.TB, feed feedOf) {
	feed.database.MakeTable("customers")
	want := []string{"customers"}
	for _, table := range integrations.WarehouseTables() {
		feed.load(t, table, []*v1.WarehouseRemoval{byRow(7), byContact(7)}, warehouseSamples[table.GetName()][0].row)
		want = append(want, table.GetName())
	}
	slices.Sort(want)
	if got := feed.database.Tables(); !slices.Equal(got, want) {
		t.Errorf("the database has the tables %v, want %v", got, want)
	}
	checkStrangersRow(t, feed.database, "customers")
}

// checkStrangersRow wants a table of MakeTable as it was made.
func checkStrangersRow(t testing.TB, database TestedDatabase, table string) {
	t.Helper()
	if got := database.Rows(table); !reflect.DeepEqual(got, []map[string]any{{"id": int64(7)}}) {
		t.Errorf("the table %s of somebody else's now holds %v", table, got)
	}
}

func checkUnmarkedTable(t testing.TB, feed feedOf) {
	feed.database.MakeTable("events")
	feed.check(t, "events")
	feed.refused(t, warehouseTableNamed(t, "events"), eventRow(1, 5, "a", nil))
	if got := feed.database.Tables(); !slices.Equal(got, []string{"events"}) {
		t.Errorf("the database has the tables %v, want events", got)
	}
	checkStrangersRow(t, feed.database, "events")
}

func checkTableOfAnotherFeed(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	other := feed
	other.name = "another-feed"
	other.load(t, events, nil, eventRow(1, 5, "a", nil))
	feed.check(t, "events")
	other.check(t)
	feed.refused(t, events, eventRow(1, 6, "b", nil))
	feed.holds(t, events, map[string]any{"id": int64(1), "version": int64(5), "action": "a"})
	other.load(t, events, nil, eventRow(2, 5, "c", nil))
}

func checkConnectionCheck(t testing.TB, feed feedOf) {
	feed.check(t)
	if got := feed.database.Tables(); len(got) != 0 {
		t.Errorf("the check left the tables %v", got)
	}
}

func checkCallersError(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	broken := errors.New("the rows could not be read")
	var rows []*v1.WarehouseRow
	var want []map[string]any
	for id := range int64(1500) {
		rows, want = append(rows, eventRow(id+1, 5, "a", nil)), append(want, map[string]any{"id": id + 1})
	}
	for name, lists := range map[string]struct {
		removals integrations.WarehouseRemovalList
		rows     integrations.WarehouseRowList
	}{
		"the removals": {brokenAfter([]*v1.WarehouseRemoval{byRow(1)}, broken), each(rows)},
		"the rows":     {nil, brokenAfter(rows, broken)},
	} {
		if response, err := feed.executor.LoadWarehouseTable(t.Context(), feed.target(events), lists.removals, lists.rows); !errors.Is(err, broken) {
			t.Errorf("an error in %s answers %v, %v", name, response, err)
		}
	}
	// The same load goes through later, whatever of it was written.
	feed.load(t, events, nil, rows...)
	feed.holds(t, events, want...)
}

func checkDeadline(t testing.TB, feed feedOf) {
	events := warehouseTableNamed(t, "events")
	feed.load(t, events, nil, eventRow(1, 5, "a", nil))
	release := sync.OnceFunc(feed.database.Hold("events"))
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	response, err := feed.executor.LoadWarehouseTable(ctx, feed.target(events), nil, each([]*v1.WarehouseRow{eventRow(2, 5, "b", nil)}))
	if err == nil && response.GetIssue() == nil {
		t.Fatal("a load that could write nothing reports a success")
	}
	// The clocks of the server and the caller differ a little, and so may what ends a statement there.
	<-ctx.Done()
	time.Sleep(time.Second)
	release()
	time.Sleep(500 * time.Millisecond)
	feed.holds(t, events, map[string]any{"id": int64(1)})
	feed.load(t, events, nil, eventRow(3, 5, "c", nil))
	feed.holds(t, events, map[string]any{"id": int64(1)}, map[string]any{"id": int64(3)})
}
