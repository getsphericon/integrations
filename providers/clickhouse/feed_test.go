package clickhouse_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/clickhouse"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const example = "example-feed"

// object is a JSON object.
type object = map[string]any

var morning = time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

func tableOf(t testing.TB, name string) *v1.WarehouseTable {
	t.Helper()
	for _, table := range warehouse.Tables() {
		if table.GetName() == name {
			return table
		}
	}
	require.FailNow(t, "the contract has no such table", name)
	return nil
}

func listOf[Item any](items []Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

func (d *database) target(table string) *v1.WarehouseTableTarget {
	d.t.Helper()
	target := d.Connection()
	target.Feed, target.Table = example, tableOf(d.t, table)
	return target
}

func removeRow(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_RowId{RowId: id}}
}

func removeContact(id int64) *v1.WarehouseRemoval {
	return &v1.WarehouseRemoval{Removed: &v1.WarehouseRemoval_ContactId{ContactId: id}}
}

// send sends a load that has to succeed.
func send(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget, removals []*v1.WarehouseRemoval, rows ...*v1.WarehouseRow) {
	t.Helper()
	response, err := executor.LoadWarehouseTable(t.Context(), target, listOf(removals), listOf(rows))
	require.NoError(t, err, "a load of %s", target.GetTable().GetName())
	require.Nil(t, response.GetIssue(), "a load of %s", target.GetTable().GetName())
}

func swap(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget) {
	t.Helper()
	response, err := executor.SwapWarehouseTable(t.Context(), target)
	require.NoError(t, err, "a swap of %s", target.GetTable().GetName())
	require.Nil(t, response.GetIssue(), "a swap of %s", target.GetTable().GetName())
}

// loadAnew puts a table with these rows in the place of the present one.
func (d *database) loadAnew(t testing.TB, executor integrations.Executor, table, name string, rows ...*v1.WarehouseRow) {
	t.Helper()
	target := d.target(table)
	target.Reload = &v1.WarehouseReload{Name: name, First: true, Last: true}
	send(t, executor, target, nil, rows...)
	target.Reload = &v1.WarehouseReload{Name: name}
	swap(t, executor, target)
}

func event(id, version int64, change func(*v1.WarehouseEvent)) *v1.WarehouseRow {
	row := &v1.WarehouseEvent{Id: id, Version: version, Action: "message.clicked", OccurredAt: timestamppb.New(morning), Properties: "{}"}
	if change != nil {
		change(row)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Event{Event: row}}
}

func by(contact int64) func(*v1.WarehouseEvent) {
	return func(row *v1.WarehouseEvent) { row.ContactId = proto.Int64(contact) }
}

func with(properties string) func(*v1.WarehouseEvent) {
	return func(row *v1.WarehouseEvent) { row.Properties = properties }
}

func contact(id int64, change func(*v1.WarehouseContact)) *v1.WarehouseRow {
	row := &v1.WarehouseContact{Id: id, Version: 1, CreatedAt: timestamppb.New(morning), CreatedVia: "api", CustomFields: "{}"}
	if change != nil {
		change(row)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_Contact{Contact: row}}
}

func movement(id, version int64, currency, amount string, at time.Time) *v1.WarehouseRow {
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: &v1.WarehouseOrderMovement{
		Id: id, Version: version, OrderId: 1, Kind: "paid", Currency: currency, Amount: amount, OccurredAt: timestamppb.New(at),
	}}}
}

// answers wants a query to give these lines of tab-separated values.
func (d *database) answers(t testing.TB, query string, want ...string) {
	t.Helper()
	assert.Equal(t, strings.Join(want, "\n"), d.run(query), query)
}

func TestAddsUpWhileTwoVersionsOfARowStand(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("order_movements"), nil)
		db.run("SYSTEM STOP MERGES order_movements__internal")
		send(t, executor, db.target("order_movements"), nil, movement(1, 1, "EUR", "0.1", morning), movement(2, 1, "EUR", "0.2", morning))
		send(t, executor, db.target("order_movements"), nil, movement(1, 2, "EUR", "12345678901234567890123456789.123456789", morning))
		db.answers(t, "SELECT count() FROM order_movements__internal", "3")
		db.answers(t, "SELECT sum(amount) FROM order_movements", "12345678901234567890123456789.323456789")
	})
}

// A property of the type NUMBER, summed by the view that shows it.
func TestSumsWholeAndFractionalNumbers(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		target := db.target("events")
		target.Views = []*v1.WarehouseView{{
			Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"},
			Properties: []*v1.WarehouseViewProperty{{Name: "amount", Type: v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, Path: []string{"amount"}}},
		}}
		// In one insert and in two, in both orders.
		send(t, executor, target, nil, event(1, 1, with(`{"amount":3}`)), event(2, 1, with(`{"amount":0.25}`)), event(3, 1, with(`{"amount":4}`)),
			event(4, 1, with(`{"amount":"5"}`)), event(5, 1, with(`{}`)))
		send(t, executor, target, nil, event(6, 1, with(`{"amount":18446744073709551616}`)))
		db.answers(t, "SELECT sum(amount) FROM message_clicked WHERE id < 6", "7.25")
		db.run("OPTIMIZE TABLE events FINAL")
		db.answers(t, "SELECT sum(amount) FROM message_clicked WHERE id < 6", "7.25")
		db.answers(t, "SELECT amount = pow(2, 64) FROM message_clicked WHERE id = 6", "1")
	})
}

// ClickHouse gives a list the type of one before it in the same insert, so what a view shows of a list must
// not depend on its neighbours.
func TestReadsAListBesideListsOfOtherTypes(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		type given struct {
			list     string
			integers []int64
			objects  string
		}
		lists := []given{
			{`[1.5]`, []int64{}, `[]`}, {`[1,2]`, []int64{1, 2}, `[]`}, {`[18446744073709551615]`, []int64{}, `[]`}, {`[{"a":1},null]`, []int64{}, `[]`},
			{`[3]`, []int64{3}, `[]`}, {`[{"a":1}]`, []int64{}, `[{"a":1}]`}, {`[{},{"b":[1]}]`, []int64{}, `[{},{"b":[1]}]`}, {`[1,"a"]`, []int64{}, `[]`},
			{`[4]`, []int64{4}, `[]`}, {`[{"c":1}]`, []int64{}, `[{"c":1}]`}, {`[]`, []int64{}, `[]`}, {`["a"]`, []int64{}, `[]`}, {`[true]`, []int64{}, `[]`},
			{`[5]`, []int64{5}, `[]`},
		}
		target := db.target("events")
		target.Views = []*v1.WarehouseView{{
			Name: "lists", Action: "message.clicked", Columns: []string{"id"},
			Properties: []*v1.WarehouseViewProperty{
				{Name: "integers", Type: v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST, Path: []string{"list"}},
				{Name: "objects", Type: v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST, Path: []string{"list"}},
			},
		}}
		for turn := range lists {
			lists := append(slices.Clone(lists[turn:]), lists[:turn]...)
			rows := lo.Map(lists, func(one given, i int) *v1.WarehouseRow {
				return event(int64(i+1), int64(turn), with(jsontest.Of(object{"list": json.RawMessage(one.list)})))
			})
			send(t, executor, target, nil, rows...)
			shown := db.Rows("lists")
			require.Len(t, shown, len(lists))
			for i, given := range lists {
				assert.Equal(t, given.integers, shown[i]["integers"], "%s as integers, with %s first", given.list, lists[0].list)
				// An older server keeps the null among objects as an empty one, if an object came before it.
				if given.list != `[{"a":1},null]` {
					jsontest.Same(t, []byte(jsontest.Of(shown[i]["objects"])), given.objects)
				}
			}
		}
	})
}

// ClickHouse lets a view's column take the place of the table's column of that name.
func TestShowsAPropertyNamedAsAColumn(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		const action = "it's ? {id:Int64} $1 @p \\ `x`"
		view := &v1.WarehouseView{Name: "shadows", Action: action, WithoutMachine: true, Columns: []string{"id"}}
		view.Properties = lo.Map([]string{"action", "machine", "properties", "version"}, func(name string, _ int) *v1.WarehouseViewProperty {
			return &v1.WarehouseViewProperty{Name: name, Type: v1.WarehouseType_WAREHOUSE_TYPE_TEXT, Path: []string{name}}
		})
		target := db.target("events")
		target.Views = []*v1.WarehouseView{view}
		send(t, executor, target, nil, event(1, 1, func(row *v1.WarehouseEvent) {
			row.Action, row.Properties = action, `{"action":"a","machine":true,"properties":"p","version":7}`
		}))
		want := []map[string]any{{"id": int64(1), "action": "a", "machine": "true", "properties": "p", "version": "7"}}
		assert.Equal(t, want, db.Rows("shadows"))
	})
}

// One value that ClickHouse refuses would fail the insert, and the feed would stand still.
func TestTakesEveryObject(t *testing.T) {
	// Nested as deep as a value may be: written out, its brackets can be counted.
	// ast-grep-ignore: no-json-as-text-in-tests
	deep := strings.Repeat(`{"a":[`, 2000) + "1" + strings.Repeat(`]}`, 2000)
	for name, c := range map[string]struct{ given, want string }{
		"64 bits":                     {`{"a":9223372036854775807,"b":-9223372036854775808,"c":18446744073709551615}`, `{"a":9223372036854775807,"b":-9223372036854775808,"c":18446744073709551615}`},
		"more than 64 bits":           {`{"a":36893488147419103232,"b":[-36893488147419103232]}`, `{"a":36893488147419103000,"b":[-36893488147419103000]}`},
		"past a double":               {`{"a":1e400,"b":-1E+400}`, `{"a":"1e400","b":"-1E+400"}`},
		"below a double":              {`{"a":1e-400}`, `{"a":0}`},
		"half a surrogate pair":       {`{"a":"x\ud800y","\udfff":1}`, `{"a":"x\ufffdy","\ufffd":1}`},
		"a surrogate pair":            {`{"a":"\ud83d\ude00"}`, `{"a":"😀"}`},
		"a key twice":                 {`{"a":1,"a":2}`, `{"a":1}`},
		"a key with a dot":            {`{"a.b":1}`, `{"a":{"b":1}}`},
		"a path twice":                {`{"a.b":1,"a":{"b":2,"c":3}}`, `{"a":{"b":1,"c":3}}`},
		"a value and a path under it": {`{"a":1,"a.b":2}`, ``},
		"empty keys":                  {`{"":1,"a":{"":2}}`, ``},
		"keys of dots":                {`{".":1,"a..b":2,".c":3,"d.":4}`, ``},
		"keys with quotes":            {"{\"`a`\":1,\"b\\\"\":2,\"c'\":3,\"d\\\\\":4,\"e\\n\\u0000\":5}", ``},
		"null and nothing":            {`{"a":null,"b":{},"c":[],"d":""}`, `{"c":[],"d":""}`},
		"texts like dates":            {`{"a":"2026-03-04","b":"2026-03-04 05:06:07","c":"12"}`, `{"a":"2026-03-04","b":"2026-03-04 05:06:07","c":"12"}`},
		"lists of everything":         {`{"a":[1,"a",null,true,2.5,{"b":1},[1,["c"]]]}`, ``},
		"too deep":                    {deep, ``},
		"HTML":                        {`{"a":"<b>&","n":1e2}`, `{"a":"<b>&","n":100}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				order := &v1.WarehouseOrder{Id: 1, Currency: "EUR", Lines: []string{c.given, `{}`}}
				send(t, executor, db.target("events"), nil, event(1, 1, with(c.given)), event(2, 1, nil))
				send(t, executor, db.target("contacts"), nil, contact(1, func(row *v1.WarehouseContact) { row.CustomFields = c.given }))
				send(t, executor, db.target("orders"), nil, &v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: order}})
				db.answers(t, "SELECT (SELECT count() FROM events), (SELECT count() FROM contacts), (SELECT count() FROM orders)", "2	1	1")
				if c.want == "" {
					return
				}
				events, contacts, orders := db.Rows("events"), db.Rows("contacts"), db.Rows("orders")
				require.Len(t, events, 2)
				require.Len(t, contacts, 1)
				require.Len(t, orders, 1)
				lines := orders[0]["lines"].([]json.RawMessage)
				require.Len(t, lines, 2)
				want := digits(t, []byte(c.want))
				assert.Equal(t, want, digits(t, events[0]["properties"].(json.RawMessage)))
				assert.Equal(t, want, digits(t, contacts[0]["custom_fields"].(json.RawMessage)))
				assert.Equal(t, want, digits(t, lines[0]))
			})
		})
	}
}

// digits is a JSON document with its numbers as they are written, but for those only a double can hold, which the server
// writes in a way of its own.
func digits(t testing.TB, document []byte) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	var value any
	require.NoError(t, decoder.Decode(&value))
	return plain(value)
}

func plain(value any) any {
	switch value := value.(type) {
	case json.Number:
		if double, err := value.Float64(); err == nil && math.Abs(double) > math.MaxUint64 {
			return double
		}
		return value.String()
	case map[string]any:
		for key, item := range value {
			value[key] = plain(item)
		}
	case []any:
		for i, item := range value {
			value[i] = plain(item)
		}
	}
	return value
}

func TestKeepsATimeThatFits(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		date := func(text string, created time.Time) func(*v1.WarehouseContact) {
			return func(row *v1.WarehouseContact) {
				row.Birthday, row.CreatedAt = proto.String(text), timestamppb.New(created)
			}
		}
		send(t, executor, db.target("contacts"), nil,
			contact(1, date("1899-12-31", time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC))), contact(2, date("1900-01-01", time.Date(1969, 12, 31, 23, 59, 59, 999999000, time.UTC))),
			contact(3, date("2299-12-31", time.Date(2261, 12, 31, 0, 0, 0, 0, time.UTC))), contact(4, date("9999-12-31", time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC))))
		db.answers(t, "SELECT birthday, created_at FROM contacts ORDER BY id",
			`\N	1900-01-01 00:00:00.000000`, "1900-01-01	1969-12-31 23:59:59.999999", "2299-12-31	2261-12-31 00:00:00.000000", `\N	2261-12-31 23:59:59.999999`)
	})
}

// The person was not known when the first version was written, and the server has not merged the two yet.
func TestRemovesAPersonWithTheOlderVersionsOfTheirRows(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil)
		db.run("SYSTEM STOP MERGES events")
		send(t, executor, db.target("events"), nil, event(1, 1, nil), event(2, 1, by(10)), event(3, 1, by(11)))
		// The third is not the person's any more, and stays.
		send(t, executor, db.target("events"), nil, event(1, 2, by(10)), event(3, 2, by(12)), event(4, 1, by(12)))
		db.run("SYSTEM START MERGES events")
		send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10), removeContact(11)})
		db.answers(t, "SELECT id, version, contact_id FROM events FINAL ORDER BY id", "3	2	12", "4	1	12")
		db.answers(t, "SELECT count() FROM events WHERE id IN (1, 2)", "0")
	})
}

// versions puts Events in parts that the server does not merge: 1 and 2 were nobody's at first and are the
// Contact 9's now, and 3 was the Contact's and is another's.
func (d *database) versions(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget, more ...*v1.WarehouseRow) {
	t.Helper()
	send(t, executor, target, nil)
	// The deletes still run.
	d.run("ALTER TABLE events MODIFY SETTING max_bytes_to_merge_at_max_space_in_pool = 1")
	d.run("INSERT INTO events (id, version, contact_id, action, occurred_at) SELECT number + 100, 1, number + 100, 'a', '2026-01-01 00:00:00' FROM numbers(100000)")
	send(t, executor, target, nil, append([]*v1.WarehouseRow{event(1, 1, nil), event(2, 1, nil), event(3, 1, by(9))}, more...)...)
	send(t, executor, target, nil, event(1, 2, by(9)), event(2, 2, by(9)))
	send(t, executor, target, nil, event(3, 2, by(12)))
}

// A profile can have the server cut a query short where it goes past a limit, and call it a success.
func TestReportsNoPartOfARemovalAsDone(t *testing.T) {
	for _, profile := range []string{
		"max_rows_in_set = 1, set_overflow_mode = 'break'", "max_rows_in_distinct = 1, distinct_overflow_mode = 'break'",
		"max_block_size = 1, max_result_rows = 1, result_overflow_mode = 'break'", "max_rows_to_read = 1, read_overflow_mode = 'break'",
		"max_rows_to_read_leaf = 1, read_overflow_mode_leaf = 'break'",
	} {
		t.Run(profile, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				db.versions(t, executor, db.target("events"))
				// The person has 200 Events more, all over the table, whose first versions are another's.
				db.run("INSERT INTO events (id, version, contact_id, action, occurred_at) SELECT number * 500 + 100, 2, 9, 'a', '2026-01-01 00:00:00' FROM numbers(200)")
				credentials := maps.Clone(db.credentials)
				credentials["username"] = db.user("GRANT "+strings.Join(everyRight, ", ")+" ON "+db.name+".* TO NAME", "ALTER USER NAME SETTINGS "+profile)
				credentials["password"] = userPassword
				target := db.target("events")
				target.Account.Access = integrations.ByCredentials(credentials)
				response, err := executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeContact(9)}), nil)
				require.NoError(t, err)
				if response.GetIssue() != nil {
					// The server refuses to go past the limit, and the removal is sent again.
					assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, response.GetIssue().GetKind())
					return
				}
				db.answers(t, "SELECT count() FROM events WHERE id IN (1, 2) OR id >= 100 AND id % 500 = 100", "0")
			})
		})
	}
}

// The settings of the user's own profile change neither what is removed nor what is held.
func TestDoesTheSameWithEveryProfile(t *testing.T) {
	const held = `{"a.b":1,"n":12,"s":"12","m":[1,"a"]}`
	for _, profile := range []string{
		"final = 1", "limit = 1", "additional_table_filters = '{''DATABASE.events'': ''id != 1''}'",
		"use_skip_indexes_if_final_exact_mode = 0", "enable_analyzer = 0", "use_query_cache = 1", "data_type_default_nullable = 1",
		"input_format_json_try_infer_numbers_from_strings = 1", "input_format_json_infer_array_of_dynamic_from_array_of_different_types = 0",
		"json_type_escape_dots_in_keys = 1", "compatibility = '24.8'",
	} {
		t.Run(profile, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				user := db.user("GRANT "+strings.Join(everyRight, ", ")+" ON "+db.name+".* TO NAME", "ALTER USER NAME SETTINGS "+strings.ReplaceAll(profile, "DATABASE", db.name))
				db.credentials["username"], db.credentials["password"] = user, userPassword
				checksFeed(t, executor, db.credentials, feature(nil))
				target := db.target("events")
				target.Views = []*v1.WarehouseView{{
					Name: "clicked", Action: "message.clicked", Columns: []string{"id"},
					Properties: []*v1.WarehouseViewProperty{{Name: "n", Type: v1.WarehouseType_WAREHOUSE_TYPE_NUMBER, Path: []string{"n"}}},
				}}
				db.versions(t, executor, target, event(4, 1, with(held)))
				send(t, executor, target, []*v1.WarehouseRemoval{removeContact(9)})
				db.answers(t, "SELECT id, version FROM events WHERE id < 100 ORDER BY id", "3	2", "4	1")
				jsontest.Same(t, []byte(db.run("SELECT toString(properties) FROM events WHERE id = 4")), `{"a":{"b":1},"m":[1,"a"],"n":12,"s":"12"}`)
				db.answers(t, "SELECT n FROM clicked WHERE id = 4", "12")
				db.loadAnew(t, executor, "contacts", "anew", contact(1, nil))
				db.answers(t, "SELECT id FROM contacts", "1")
			})
		})
	}
}

// A server that keeps the digests of its inserts, as one with replicas does, drops one it has seen.
func TestTakesARowAgainAfterItsRemoval(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil)
		db.run("ALTER TABLE events MODIFY SETTING non_replicated_deduplication_window = 100")
		for range 2 {
			send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeRow(1)}, event(1, 1, nil))
			db.answers(t, "SELECT id FROM events", "1")
		}
	})
}

// A delete waits for the merges of its table. What the client gave up on ends by the deadline, and what is left
// of the delete takes out no row that comes after.
func TestLeavesNoStatementRunningPastItsCall(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 1, by(10)), event(2, 1, nil))
		db.run("SYSTEM STOP MERGES events")
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		removals := []*v1.WarehouseRemoval{removeContact(10)}
		response, err := executor.LoadWarehouseTable(ctx, db.target("events"), listOf(removals), nil)
		if err == nil {
			// The server gave up first.
			assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, response.GetIssue().GetKind())
		}
		<-ctx.Done()
		db.answers(t, "SELECT count() FROM system.processes WHERE current_database = currentDatabase() AND query_id != queryID()", "0")
		db.run("INSERT INTO events (id, version, contact_id) VALUES (1, 1, 10)")
		db.run("SYSTEM START MERGES events")
		// It waits for the delete before it, and removes nothing itself.
		db.run("DELETE FROM events WHERE id = 99")
		db.answers(t, "SELECT id FROM events ORDER BY id", "1", "2")
	})
}

// A write whose answer is lost may still run, so it must not be answered as if it was over.
func TestDoesNotKnowTheOutcomeOfALostAnswer(t *testing.T) {
	load := func(t *testing.T, executor integrations.Executor, target *v1.WarehouseTableTarget) error {
		_, err := executor.LoadWarehouseTable(t.Context(), target, listOf([]*v1.WarehouseRemoval{removeRow(1)}), listOf([]*v1.WarehouseRow{event(2, 1, nil)}))
		return err
	}
	for lost, call := range map[string]func(t *testing.T, executor integrations.Executor, target *v1.WarehouseTableTarget) error{
		"CREATE TABLE": load, "DELETE FROM": load, "INSERT INTO": load,
		"MODIFY COMMENT": func(t *testing.T, executor integrations.Executor, target *v1.WarehouseTableTarget) error {
			target.Reload = &v1.WarehouseReload{Name: "after", First: true, Last: true}
			_, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
			return err
		},
		"EXCHANGE TABLES": func(t *testing.T, executor integrations.Executor, target *v1.WarehouseTableTarget) error {
			target.Reload = &v1.WarehouseReload{Name: "after", First: true, Last: true}
			send(t, executor, target, nil)
			target.Reload = &v1.WarehouseReload{Name: "after"}
			_, err := executor.SwapWarehouseTable(t.Context(), target)
			return err
		},
	} {
		t.Run(lost, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				db.loadAnew(t, executor, "events", "before", event(1, 1, nil))
				if lost == "CREATE TABLE" {
					db.run("DROP TABLE events")
				}
				reached := false
				target := db.target("events")
				target.Account.Access = integrations.ByCredentials(db.through(func(statement string) (string, bool) {
					reached = reached || strings.Contains(statement, lost)
					return "", !strings.Contains(statement, lost)
				}))
				// It is the adapter's own error, and not the end of the call's time.
				require.ErrorContains(t, call(t, executor, target), "failed")
				assert.True(t, reached)
			})
		})
	}
}

func TestRepairsTheViewInFrontOfTheRows(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		fewer := db.target("contacts")
		fewer.Table.Columns = slices.DeleteFunc(fewer.GetTable().GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == "city" })
		send(t, executor, fewer, nil, contact(1, nil))
		// The call was cut off after it had added the column, or made the table.
		db.run("ALTER TABLE contacts__internal ADD COLUMN city Nullable(String)")
		send(t, executor, db.target("contacts"), nil, contact(2, func(row *v1.WarehouseContact) { row.City = proto.String("Athens") }))
		db.answers(t, "SELECT id, city FROM contacts ORDER BY id", `1	\N`, "2	Athens")
		db.run("DROP VIEW contacts")
		send(t, executor, fewer, nil)
		// A load that names fewer columns takes none away.
		db.answers(t, "SELECT id, city FROM contacts ORDER BY id", `1	\N`, "2	Athens")
	})
}

// The table of a feed that stood before `source` became `created_via` in the contract.
func TestKeepsAColumnThatTheContractNoLongerHas(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		imported := func(row *v1.WarehouseContact) { row.CreatedVia = "import" }
		send(t, executor, db.target("contacts"), nil, contact(1, nil))
		db.run("ALTER TABLE contacts__internal RENAME COLUMN created_via TO source")
		const contacts = "SELECT id, source, created_via FROM contacts ORDER BY id"
		send(t, executor, db.target("contacts"), nil, contact(2, imported))
		db.answers(t, contacts, "1\tapi\t", "2\t\timport")
		send(t, executor, db.target("contacts"), nil, contact(1, nil))
		db.answers(t, contacts, "1\t\tapi", "2\t\timport")
		anew := db.target("contacts")
		anew.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
		send(t, executor, anew, nil, contact(1, nil), contact(2, imported))
		anew.Reload = &v1.WarehouseReload{Name: "anew"}
		swap(t, executor, anew)
		db.answers(t, "SELECT count() FROM system.columns WHERE database = currentDatabase() AND name = 'source'", "0")
		db.answers(t, "SELECT id, created_via FROM contacts ORDER BY id", "1\tapi", "2\timport")
	})
}

// replacement is a table with a row before a load anew and another one after it.
type replacement struct {
	table, rows   string
	before, after *v1.WarehouseRow
}

func replacements() []replacement {
	return []replacement{
		{"events", "events", event(1, 1, nil), event(2, 1, nil)},
		{"contacts", "contacts__internal", contact(1, nil), contact(2, nil)},
	}
}

// changes tells the statements of a swap that change something.
func changes(statement string) bool {
	return slices.ContainsFunc([]string{"EXCHANGE", "RENAME", "DROP", "CREATE"}, func(verb string) bool { return strings.HasPrefix(statement, verb) })
}

// A swap is cut off before each of its statements in turn, also where the EXCHANGE of an earlier call came
// late and undid its own. The next call finishes it, whether that is the swap again or a load that gives the
// other table up.
func TestFinishesASwapThatWasCutOff(t *testing.T) {
	for _, c := range replacements() {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, late %t", c.table, late), func(t *testing.T) {
				each(t, func(t *testing.T, executor integrations.Executor, db *database) {
					for cut, whole := 0, false; !whole; cut++ {
						for _, given := range []string{"a swap", "a load"} {
							target := db.target(c.table)
							// The new table has a column more, which the view shows once the swap is over.
							target.Table.Columns = slices.DeleteFunc(target.GetTable().GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == "city" })
							send(t, executor, target, nil, c.before)
							stood := db.Tables()
							target = db.target(c.table)
							target.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
							send(t, executor, target, nil, c.after)
							target.Reload = &v1.WarehouseReload{Name: "anew"}

							seen, comes, exchanged := 0, late, false
							target.Account.Access = integrations.ByCredentials(db.through(func(statement string) (string, bool) {
								if comes && exchanged {
									comes = false
									db.runBetween("EXCHANGE TABLES " + c.rows + " AND " + c.table + "__new")
								}
								exchanged = strings.HasPrefix(statement, "EXCHANGE")
								if !changes(statement) {
									return "", true
								}
								seen++
								return "", seen <= cut
							}))
							response, err := executor.SwapWarehouseTable(t.Context(), target)
							if whole = seen <= cut; whole {
								require.NoError(t, err, "a swap of %d statements", seen)
								assert.Nil(t, response.GetIssue(), "a swap of %d statements", seen)
							} else {
								require.ErrorContains(t, err, "failed", "a swap cut off after %d statements", cut)
							}
							target.Account.Access = integrations.ByCredentials(db.credentials)
							if given == "a swap" {
								swap(t, executor, target)
								got := db.Rows(c.table)
								require.Len(t, got, 1, "cut off after %d statements", cut)
								assert.Equal(t, int64(2), got[0]["id"], "cut off after %d statements", cut)
								assert.Len(t, got[0], len(target.GetTable().GetColumns()), "cut off after %d statements", cut)
							} else {
								// What a cut-off leaves is never a table that is missing.
								target.Reload, target.Continues = nil, true
								send(t, executor, target, nil)
							}
							assert.Equal(t, stood, db.Tables(), "cut off after %d statements, and then %s", cut, given)
							for _, name := range db.Tables() {
								db.run("DROP TABLE " + clickhouse.Identifier(name))
							}
						}
					}
				})
			})
		}
	}
}

// The EXCHANGE of a call whose answer was lost is still on its way when the swap is sent again. Wherever it
// comes among the statements of that one, the new table stands in the end.
func TestSwapsWhileAnEarlierExchangeComesLate(t *testing.T) {
	for _, c := range replacements() {
		t.Run(c.table, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				for at, came := 0, true; came; at++ {
					send(t, executor, db.target(c.table), nil, c.before)
					stood := db.Tables()
					target := db.target(c.table)
					target.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
					send(t, executor, target, nil, c.after)
					target.Reload = &v1.WarehouseReload{Name: "anew"}
					seen := 0
					came = false
					target.Account.Access = integrations.ByCredentials(db.through(func(string) (string, bool) {
						if seen == at {
							came = true
							// Where the other table is gone, it does nothing.
							if _, err := db.ask("", "EXCHANGE TABLES "+c.rows+" AND "+c.table+"__new"); err != nil {
								assert.ErrorContains(t, err, "UNKNOWN_TABLE", "with an exchange before statement %d", at)
							}
						}
						seen++
						return "", true
					}))
					// It may answer that it did not do it, and is sent again. What it may not do is to lose the table.
					response, err := executor.SwapWarehouseTable(t.Context(), target)
					require.NoError(t, err, "with an exchange before statement %d", at)
					assert.False(t, response.GetIncompleteReload(), "with an exchange before statement %d", at)
					if response.GetIssue() != nil {
						swap(t, executor, target)
					}
					got := db.Rows(c.table)
					require.Len(t, got, 1, "with an exchange before statement %d", at)
					assert.Equal(t, int64(2), got[0]["id"], "with an exchange before statement %d", at)
					assert.Equal(t, stood, db.Tables(), "with an exchange before statement %d", at)
					for _, name := range db.Tables() {
						db.run("DROP TABLE " + clickhouse.Identifier(name))
					}
				}
			})
		})
	}
}

// Whatever stands under a name that the feed uses for itself is left alone.
func TestRefusesATableUnderEachOfItsNames(t *testing.T) {
	for _, name := range []string{"tags", "tags__internal", "tags__new", "tags__old"} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				db.MakeTable(name)
				response, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, nil)
				require.NoError(t, err)
				same(t, &v1.LoadWarehouseTableResponse{Issue: setup(""), ForeignTable: true}, response)
				foreign := feature(setup(""))
				foreign.ForeignTables = []string{"tags"}
				checksFeed(t, executor, db.credentials, foreign)
				db.answers(t, "SELECT id FROM "+clickhouse.Identifier(name), "7")
				assert.Equal(t, []string{name}, db.Tables())
			})
		})
	}
}

// A person who was erased does not wait until the user of the feed has a right again that only a change needs.
func TestRemovesBeforeItChangesAnything(t *testing.T) {
	without := func(name string) func(*v1.WarehouseTableTarget) {
		return func(target *v1.WarehouseTableTarget) {
			target.Table.Columns = slices.DeleteFunc(target.GetTable().GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == name })
		}
	}
	part := func(target *v1.WarehouseTableTarget) { target.Reload = &v1.WarehouseReload{Name: "anew"} }
	for name, c := range map[string]struct {
		// before changes the load that brings the person, and after the one that takes them out.
		before, after func(*v1.WarehouseTableTarget)
		lost          string
		leftover      bool
		// nameless is a table that does not know whose its rows are.
		nameless bool
		in       string
	}{
		"a view": {
			after: func(target *v1.WarehouseTableTarget) {
				target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
			}, lost: "CREATE VIEW, CREATE TABLE", in: "events",
		},
		"a column": {before: without("channel"), lost: "ALTER ADD COLUMN", in: "events"},
		"a column of a part": {before: func(target *v1.WarehouseTableTarget) {
			without("channel")(target)
			target.Reload = &v1.WarehouseReload{Name: "anew", First: true}
		}, after: part, lost: "ALTER ADD COLUMN", in: "events__new"},
		"the column of the Contact": {nameless: true, lost: "ALTER ADD COLUMN", in: "events"},
		"what a load anew left":     {lost: "DROP TABLE", leftover: true, in: "events"},
		"the removal itself":        {before: without("channel"), lost: "ALTER DELETE", in: "events"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				grant := "GRANT " + strings.Join(everyRight, ", ") + " ON " + db.name + ".* TO NAME"
				user := db.user(grant)
				db.credentials["username"], db.credentials["password"] = user, userPassword
				target := func(change func(*v1.WarehouseTableTarget)) *v1.WarehouseTableTarget {
					target := db.target("events")
					if change != nil {
						change(target)
					}
					return target
				}
				send(t, executor, target(c.before), nil, event(1, 1, by(10)), event(2, 1, by(11)))
				if c.nameless {
					db.run("ALTER TABLE events DROP INDEX by_contact, DROP COLUMN contact_id")
				}
				if c.leftover {
					send(t, executor, target(func(target *v1.WarehouseTableTarget) {
						target.Reload = &v1.WarehouseReload{Name: "anew", First: true}
					}), nil)
				}
				db.run("REVOKE " + c.lost + " ON " + db.name + ".* FROM " + user)

				removals := []*v1.WarehouseRemoval{removeRow(1), removeContact(11)}
				response, err := executor.LoadWarehouseTable(t.Context(), target(c.after), listOf(removals), listOf([]*v1.WarehouseRow{event(3, 1, by(12))}))
				require.NoError(t, err)
				same(t, &v1.LoadWarehouseTableResponse{Issue: denied()}, response)
				var left []string
				if c.lost == "ALTER DELETE" || c.nameless {
					left = []string{"1", "2"}
				}
				db.answers(t, "SELECT id FROM "+c.in+" ORDER BY id", left...)

				db.run(strings.ReplaceAll(grant, "NAME", user))
				send(t, executor, target(c.after), removals, event(3, 1, by(12)))
				left = []string{"3"}
				if c.nameless {
					left = []string{"2", "3"}
				}
				db.answers(t, "SELECT id FROM "+c.in+" ORDER BY id", left...)
			})
		})
	}
}

// The swap was given up, and its EXCHANGE comes while the next load is at work.
func TestRemovesFromTheTableThatALateExchangePutsInPlace(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 1, by(10)))
		full := db.target("events")
		full.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
		send(t, executor, full, nil, event(1, 1, by(10)), event(2, 1, by(11)))
		var late sync.Once
		target := db.target("events")
		target.Account.Access = integrations.ByCredentials(db.through(func(statement string) (string, bool) {
			if strings.HasPrefix(statement, "DROP TABLE") {
				late.Do(func() {
					db.runBetween("EXCHANGE TABLES events AND events__new")
				})
			}
			return "", true
		}))
		send(t, executor, target, []*v1.WarehouseRemoval{removeContact(10)})
		db.answers(t, "SELECT id FROM events", "2")
	})
}

// The server hides a table from a user without rights on it, so one that is not seen may still stand: the
// history would be sent again beside it.
func TestTakesNoLostGrantForADroppedTable(t *testing.T) {
	for _, lost := range []string{"*", "events", "events__new", "events__old"} {
		t.Run(lost, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				grant := "GRANT " + strings.Join(everyRight, ", ") + " ON " + db.name + ".* TO NAME"
				user := db.user(grant)
				db.credentials["username"], db.credentials["password"] = user, userPassword
				send(t, executor, db.target("events"), nil, event(1, 1, nil))
				full := db.target("events")
				full.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
				send(t, executor, full, nil, event(2, 1, nil))
				stood := db.Tables()
				db.run("REVOKE ALL ON " + db.name + "." + lost + " FROM " + user)

				target := func(change func(*v1.WarehouseTableTarget)) *v1.WarehouseTableTarget {
					target := db.target("events")
					change(target)
					return target
				}
				for name, target := range map[string]*v1.WarehouseTableTarget{
					"a load":                target(func(*v1.WarehouseTableTarget) {}),
					"a load that continues": target(func(target *v1.WarehouseTableTarget) { target.Continues = true }),
					"a part":                target(func(target *v1.WarehouseTableTarget) { target.Reload = &v1.WarehouseReload{Name: "anew"} }),
				} {
					response, err := executor.LoadWarehouseTable(t.Context(), target, nil, listOf([]*v1.WarehouseRow{event(3, 1, nil)}))
					require.NoError(t, err, name)
					same(t, &v1.LoadWarehouseTableResponse{Issue: denied()}, response, name)
				}
				full.Reload = &v1.WarehouseReload{Name: "anew"}
				response, err := executor.SwapWarehouseTable(t.Context(), full)
				require.NoError(t, err)
				same(t, &v1.SwapWarehouseTableResponse{Issue: denied()}, response)
				assert.Equal(t, stood, db.Tables())
				db.answers(t, "SELECT id FROM events", "1")

				db.run(strings.ReplaceAll(grant, "NAME", user))
				swap(t, executor, full)
				db.answers(t, "SELECT id FROM events", "2")
			})
		})
	}
}

// A grant can be lost between two statements of a swap, which then sees nothing where it has put a table.
func TestTakesNoGrantLostDuringASwapForAnUnfinishedLoad(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		grant := "GRANT " + strings.Join(everyRight, ", ") + " ON " + db.name + ".* TO NAME"
		user := db.user(grant)
		db.credentials["username"], db.credentials["password"] = user, userPassword
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		target := db.target("events")
		target.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
		send(t, executor, target, nil, event(2, 1, nil))
		target.Reload = &v1.WarehouseReload{Name: "anew"}
		renamed := false
		target.Account.Access = integrations.ByCredentials(db.through(func(statement string) (string, bool) {
			if renamed {
				db.runBetween("REVOKE ALL ON " + db.name + ".* FROM " + user)
			}
			renamed = strings.HasPrefix(statement, "RENAME")
			return "", true
		}))
		response, err := executor.SwapWarehouseTable(t.Context(), target)
		require.NoError(t, err)
		same(t, &v1.SwapWarehouseTableResponse{Issue: denied()}, response)
		db.run(strings.ReplaceAll(grant, "NAME", user))
		target.Account.Access = integrations.ByCredentials(db.credentials)
		swap(t, executor, target)
		db.answers(t, "SELECT id FROM events", "2")
	})
}

// A copy of a table has its comment too, and with it the mark.
func TestLeavesACopyOfATableAlone(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		db.run("CREATE TABLE message_clicked AS events")
		db.run("INSERT INTO message_clicked SELECT * FROM events")
		target := db.target("events")
		target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
		response, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
		require.NoError(t, err)
		same(t, &v1.LoadWarehouseTableResponse{Issue: setup(""), ForeignViews: []string{"message_clicked"}}, response)
		db.answers(t, "SELECT count() FROM message_clicked", "1")
	})
}

// A column of a wrong type is not repaired and not waited for, and the answer has nothing of the rows.
func TestSaysThatATableWasChanged(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		send(t, executor, db.target("tags"), nil)
		db.run("ALTER TABLE tags__internal MODIFY COLUMN name Int64")
		row := &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: 1, Name: "ann@example.com"}}}
		response, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, listOf([]*v1.WarehouseRow{row}))
		require.NoError(t, err)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, response.GetIssue().GetKind())
		assert.NotContains(t, response.String(), "ann@")
	})
}

// spend is what a campaign spent, id empty for one that has only a name.
func spend(row int64, id, name, amount string) *v1.WarehouseRow {
	spent := &v1.WarehouseAdSpend{Id: row, Version: 1, Origin: "file", CampaignName: name, Day: "2026-03-04", Currency: "EUR", Spend: amount}
	if id != "" {
		spent.CampaignId = proto.String(id)
	}
	return &v1.WarehouseRow{Row: &v1.WarehouseRow_AdSpend{AdSpend: spent}}
}

func campaignSpend() []*v1.WarehouseView {
	return []*v1.WarehouseView{{
		Name: "campaign_spend", Columns: []string{"id", "currency", "spend"},
		Subject: &v1.WarehouseViewSubject{Name: "campaign", KnownById: "campaign_has_id", IdColumn: "campaign_id", NameColumn: "campaign_name"},
	}}
}

// guide is the blocks of SQL in the README, with the names of this test in the place of its own.
func guide(t testing.TB, db *database) []string {
	t.Helper()
	text, err := os.ReadFile("README.md")
	require.NoError(t, err)
	var blocks []string
	for i, part := range strings.Split(string(text), "```") {
		if statement, ok := strings.CutPrefix(part, "sql\n"); ok && i%2 == 1 {
			statement = strings.NewReplacer("DATABASE feed", "DATABASE "+db.name, "feed.", db.name+".", "reports", db.name+"_reports",
				"USER feed", "USER user_"+db.name, "TO feed", "TO user_"+db.name, "analyst", "analyst_"+db.name).Replace(statement)
			blocks = append(blocks, strings.TrimSpace(statement))
		}
	}
	require.Len(t, blocks, 13)
	return blocks
}

func (d *database) runAll(block string) {
	d.t.Helper()
	for statement := range strings.SplitSeq(block, ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			d.run(statement)
		}
	}
}

// The whole of the README: its users with its grants, its queries and its materialized view, over a load, a
// load anew and one more load.
func TestDoesWhatTheGuideSays(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		blocks := guide(t, db)
		setup, readers, queries, own, purge := blocks[0], blocks[1], blocks[2:len(blocks)-2], blocks[len(blocks)-2], blocks[len(blocks)-1]
		t.Cleanup(func() {
			db.run("DROP DATABASE IF EXISTS " + db.name + "_reports")
			db.run("DROP USER IF EXISTS user_" + db.name + ", analyst_" + db.name)
		})
		db.run("DROP DATABASE " + db.name)
		// The administrator's own statement names no database.
		db.runAll(setup)
		db.runAll(readers)
		// The server refuses to drop a table of more than 50 GB, here of more than a byte.
		db.run("ALTER USER user_" + db.name + " SETTINGS max_table_size_to_drop = 1, max_partition_size_to_drop = 1")
		db.credentials["username"], db.credentials["password"] = "user_"+db.name, userPassword
		checksFeed(t, executor, db.credentials, feature(nil))

		click := func(id, contact, broadcast int64, at time.Time) *v1.WarehouseRow {
			return event(id, 1, func(row *v1.WarehouseEvent) {
				row.ContactId, row.BroadcastId, row.OccurredAt = proto.Int64(contact), proto.Int64(broadcast), timestamppb.New(at)
				row.Channel, row.Properties = proto.String("email"), `{"url":"https://example.com"}`
			})
		}
		paid := func(id int64, amount string) *v1.WarehouseRow {
			return event(id, 1, func(row *v1.WarehouseEvent) {
				row.Action, row.OccurredAt, row.Properties = "order.completed", timestamppb.New(morning.Add(time.Hour)), jsontest.Of(object{"amount": json.RawMessage(amount)})
				row.ContactId = proto.Int64(1)
			})
		}
		software := click(4, 2, 1, morning)
		software.GetEvent().Machine = true
		order := func(id, automation int64, lines ...string) *v1.WarehouseRow {
			return &v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{
				Id: id, Version: 1, ExternalId: "1", Currency: "EUR", Lines: lines, AutomationId: proto.Int64(automation),
			}}}
		}
		name := func(country string, tags ...int64) func(*v1.WarehouseContact) {
			return func(row *v1.WarehouseContact) {
				row.Email, row.Country, row.TagIds = proto.String(map[int64]string{1: "ann@example.com", 2: "ben@example.com"}[row.GetId()]), proto.String(country), tags
			}
		}
		next := morning.Add(24 * time.Hour)
		rows := map[string][]*v1.WarehouseRow{
			"events":          {click(1, 1, 1, morning), click(2, 2, 1, morning), click(3, 1, 2, next), software, paid(5, "3"), paid(6, "2.5")},
			"contacts":        {contact(1, name("GR", 1, 2)), contact(2, name("GR", 1)), contact(3, name("DE"))},
			"orders":          {order(1, 1, `{"name":"Tea","quantity":2}`, `{"name":"Cup"}`), order(2, 1, `{"name":"Tea"}`), order(3, 2)},
			"order_movements": {movement(1, 1, "EUR", "10.10", morning), movement(2, 1, "EUR", "-0.2", morning), movement(3, 1, "JPY", "500", morning), movement(4, 1, "EUR", "5", next)},
			"broadcasts": {
				{Row: &v1.WarehouseRow_Broadcast{Broadcast: &v1.WarehouseBroadcast{Id: 1, Version: 1, Name: "Spring"}}},
				{Row: &v1.WarehouseRow_Broadcast{Broadcast: &v1.WarehouseBroadcast{Id: 2, Version: 1, Name: "Summer"}}},
			},
			"automations": {
				{Row: &v1.WarehouseRow_Automation{Automation: &v1.WarehouseAutomation{Id: 1, Version: 1, Name: "Welcome"}}},
				{Row: &v1.WarehouseRow_Automation{Automation: &v1.WarehouseAutomation{Id: 2, Version: 1, Name: "Return"}}},
			},
			"tags": {
				{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: 1, Version: 1, Name: "vip"}}},
				{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: 2, Version: 1, Name: "new"}}},
			},
			"ad_spend": {spend(1, "1", "Spring", "10.10"), spend(2, "", "Spring", "5"), spend(3, "", "Poster", "3")},
		}
		target := db.target("events")
		target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
		send(t, executor, target, nil)
		spent := db.target("ad_spend")
		spent.Views = campaignSpend()
		send(t, executor, spent, nil)
		db.runAll(own)
		wants := map[string][]string{
			"AS revenue":   {"2026-03-04	EUR	9.9", "2026-03-04	JPY	500", "2026-03-05	EUR	5"},
			"AS broadcast": {"Spring	2", "Summer	1"},
			"ann@example.com": {
				`2026-03-04 05:06:07.000000	message.clicked	email	{"url":"https:\\/\\/example.com"}`, `2026-03-04 06:06:07.000000	order.completed	\N	{"amount":2.5}`,
				`2026-03-04 06:06:07.000000	order.completed	\N	{"amount":3}`, `2026-03-05 05:06:07.000000	message.clicked	email	{"url":"https:\\/\\/example.com"}`,
			},
			"SELECT country": {"GR	2", "DE	1"},
			"AS product":     {"Tea	2", "Cup	1"},
			"AS automation":  {"Welcome	2", "Return	1"},
			"AS tag":         {"vip	2", "new	1"},
			"AS total":       {"5.5"},
			"AS spend":       {"1	true	EUR	15.1", "Poster	false	EUR	3"},
		}
		// asked runs each query of the guide as the reader.
		asked := func() {
			t.Helper()
			for _, query := range queries {
				found := false
				for part, want := range wants {
					if !strings.Contains(query, part) {
						continue
					}
					found = true
					got, err := db.ask("analyst_"+db.name, strings.TrimSuffix(query, ";"))
					lines := strings.Split(got, "\n")
					if part == "ann@example.com" {
						// Two of the Events happened at one time.
						slices.Sort(lines)
					}
					if assert.NoError(t, err, query) {
						assert.Equal(t, want, lines, query)
					}
				}
				assert.True(t, found, "no answer is known for\n%s", query)
			}
		}
		for table, rows := range rows {
			send(t, executor, db.target(table), nil, rows...)
		}
		asked()
		clicks := "SELECT id FROM " + db.name + "_reports.clicks FINAL ORDER BY id"
		db.answers(t, clicks, "1", "2", "3", "4")
		// The same Events come again, and the server has not merged the two.
		db.run("SYSTEM STOP MERGES events")
		send(t, executor, db.target("events"), nil, rows["events"]...)
		asked()

		for table, rows := range rows {
			db.loadAnew(t, executor, table, "anew", rows...)
		}
		// The grants hold, and the materialized view has no row twice.
		asked()
		db.answers(t, clicks, "1", "2", "3", "4")
		send(t, executor, target, nil, click(7, 2, 2, next))
		wants["AS broadcast"] = []string{"Spring	2", "Summer	2"}
		asked()
		db.answers(t, clicks, "1", "2", "3", "4", "7")
		got, err := db.ask("analyst_"+db.name, "SELECT count() FROM message_clicked")
		require.NoError(t, err)
		assert.Equal(t, "5", got)

		removed := "SELECT count() FROM events WHERE id = 7 SETTINGS apply_deleted_mask = "
		db.run("OPTIMIZE TABLE events FINAL")
		send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeRow(7)})
		db.answers(t, removed+"1", "0")
		db.answers(t, removed+"0", "1")
		db.runAll(purge)
		db.answers(t, removed+"0", "0")
	})
}

// A load of more rows and more removals than one statement takes.
func TestTakesALargeLoad(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		const count = 60_000
		rows := lo.Times(count, func(i int) *v1.WarehouseRow { return event(int64(i+1), 1, by(int64(i+1))) })
		send(t, executor, db.target("events"), nil, rows...)
		db.answers(t, "SELECT count(), uniqExact(id) FROM events", "60000	60000")
		var removals []*v1.WarehouseRemoval
		for id := range int64(11_000) {
			removals = append(removals, removeRow(id+1), removeContact(count-id))
		}
		send(t, executor, db.target("events"), removals, rows[0])
		db.answers(t, "SELECT count(), min(id), max(id) FROM events", "38001	1	49000")
	})
}
