package postgres_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/jackc/pgx/v5/pgproto3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const example = "example-feed"

var morning = time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

func listOf[Item any](items []Item) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

func (d *feedDatabase) target(name string) *v1.WarehouseTableTarget {
	d.t.Helper()
	tables := warehouse.Tables()
	at := slices.IndexFunc(tables, func(table *v1.WarehouseTable) bool { return table.GetName() == name })
	if at < 0 {
		d.t.Fatalf("the contract has no table %s", name)
	}
	target := d.Connection()
	target.Feed, target.Table = example, tables[at]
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
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a load of %s answers %v, %v", target.GetTable().GetName(), response, err)
	}
}

func swap(t testing.TB, executor integrations.Executor, target *v1.WarehouseTableTarget) {
	t.Helper()
	response, err := executor.SwapWarehouseTable(t.Context(), target)
	if err != nil || response.GetIssue() != nil {
		t.Fatalf("a swap of %s answers %v, %v", target.GetTable().GetName(), response, err)
	}
}

// beside loads a table beside the present one, and is the target of its swap.
func (d *feedDatabase) beside(t testing.TB, executor integrations.Executor, table, name string, rows ...*v1.WarehouseRow) *v1.WarehouseTableTarget {
	t.Helper()
	target := d.target(table)
	target.Reload = &v1.WarehouseReload{Name: name, First: true, Last: true}
	send(t, executor, target, nil, rows...)
	target.Reload = &v1.WarehouseReload{Name: name}
	return target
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

func clicked(properties ...*v1.WarehouseViewProperty) []*v1.WarehouseView {
	return []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}, Properties: properties}}
}

func property(name string, kind v1.WarehouseType) *v1.WarehouseViewProperty {
	return &v1.WarehouseViewProperty{Name: name, Type: kind, Path: []string{name}}
}

// through is the settings that reach the server by a way of the test's own. It hands what the adapter sends to pass,
// which answers what goes on, and whether the adapter hears of the server after that.
func (d *feedDatabase) through(pass func(sent []byte) (on []byte, hears bool)) map[string]string {
	d.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		d.t.Fatal(err)
	}
	ended := make(chan struct{})
	d.t.Cleanup(func() { close(ended); _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = client.Close() }()
				server, err := net.Dial("tcp", d.address.Host)
				if err != nil {
					return
				}
				go func() {
					// The server sees no end of a connection that broke, as with a network that went away.
					buffer := make([]byte, 64<<10)
					for {
						n, err := server.Read(buffer)
						if err != nil {
							_ = client.Close()
							return
						}
						_, _ = client.Write(buffer[:n])
					}
				}()
				defer func() { <-ended; _ = server.Close() }()
				buffer := make([]byte, 64<<10)
				for {
					n, err := client.Read(buffer)
					if err != nil {
						return
					}
					on, hears := pass(buffer[:n])
					if !hears {
						_ = client.Close()
					}
					if _, err := server.Write(on); err != nil || !hears {
						return
					}
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	return d.with(map[string]string{"host": host, "port": port})
}

// isCommit finds the COMMIT of a transaction, as a message of the protocol.
func isCommit(sent []byte) bool { return bytes.Contains(sent, []byte("Q\x00\x00\x00\x0bcommit\x00")) }

// A COMMIT that was carried out and not answered is not known to be, so it is no answer. The same call again changes
// nothing.
func TestDoesNotKnowTheOutcomeOfALostCommit(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("tags"), nil)
		for _, arrives := range []bool{true, false} {
			target := db.beside(t, executor, "events", fmt.Sprintf("arrives-%t", arrives), event(1, 1, nil))
			target.Account.Access = integrations.ByCredentials(db.through(func(sent []byte) ([]byte, bool) {
				if !isCommit(sent) {
					return sent, true
				}
				if arrives {
					return sent, false
				}
				return nil, false
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			response, err := executor.SwapWarehouseTable(ctx, target)
			if err == nil {
				t.Errorf("a swap whose answer was lost answers %v", response)
			}
			<-ctx.Done()
			cancel()
			target.Account.Access = integrations.ByCredentials(db.credentials)
			swap(t, executor, target)
			db.answers(t, "SELECT id FROM NAME.events", "1")
			if got := db.Tables(); !slices.Equal(got, []string{"events", "events__internal", "tags", "tags__internal"}) {
				t.Errorf("after a lost swap the schema has %v", got)
			}
		}
	})
}

// The rows of a call that was given up are on their way when the person is removed. The removal waits for them.
func TestRemovesWhatALostCallStillWrites(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil)
		held, release, lost := make(chan struct{}), make(chan struct{}), make(chan struct{})
		commits := 0
		target := db.target("events")
		target.Account.Access = integrations.ByCredentials(db.through(func(sent []byte) ([]byte, bool) {
			// The first ends the look at the tables, the second the rows.
			if isCommit(sent) {
				if commits++; commits == 2 {
					close(held)
					<-release
				}
			}
			return sent, true
		}))
		ctx, giveUp := context.WithCancel(t.Context())
		go func() {
			defer close(lost)
			if response, err := executor.LoadWarehouseTable(ctx, target, nil, listOf([]*v1.WarehouseRow{event(1, 1, by(10))})); err == nil {
				t.Errorf("a load that was given up answers %v", response)
			}
		}()
		<-held
		giveUp()
		<-lost
		time.AfterFunc(500*time.Millisecond, func() { close(release) })
		send(t, executor, db.target("events"), []*v1.WarehouseRemoval{removeContact(10)})
		// The COMMIT has come, and its session has ended.
		<-release
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if open, err := db.ask(db.admin, "SELECT FROM pg_stat_activity WHERE usename = 'NAME'"); err != nil || len(open) == 0 {
				break
			}
		}
		db.answers(t, "SELECT count(*) FROM NAME.events", "0")
	})
}

// The network to a call went away in the middle of its transaction, and the server hears nothing of it.
func TestLeavesNoTransactionOpenPastItsCall(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil)
		commits := 0
		target := db.target("events")
		target.Account.Access = integrations.ByCredentials(db.through(func(sent []byte) ([]byte, bool) {
			if isCommit(sent) {
				if commits++; commits == 2 {
					return nil, false
				}
			}
			return sent, true
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if response, err := executor.LoadWarehouseTable(ctx, target, nil, listOf([]*v1.WarehouseRow{event(1, 1, nil)})); err == nil {
			t.Errorf("a load that broke off answers %v", response)
		}
		open := "SELECT count(*) FROM pg_stat_activity WHERE usename = 'NAME' AND xact_start IS NOT NULL"
		db.answers(t, open, "1")
		<-ctx.Done()
		time.Sleep(500 * time.Millisecond)
		db.answers(t, open, "0")
		db.answers(t, "SELECT count(*) FROM NAME.events", "0")
	})
}

// What a user or a database has set for each session changes neither what is written nor how long it may take.
func TestDoesTheSameWithEverySettingOfTheUser(t *testing.T) {
	for _, setting := range []string{
		"search_path = 'NAME'", "DateStyle = 'SQL, DMY'", "TimeZone = 'Asia/Tokyo'", "default_transaction_isolation = 'serializable'",
		"statement_timeout = '200ms'", "lock_timeout = '100ms'", "synchronous_commit = off", "client_encoding = 'LATIN1'", "plan_cache_mode = force_generic_plan",
	} {
		t.Run(setting, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				// A function that a name without its schema would find.
				db.run("CREATE FUNCTION NAME.jsonb_typeof(jsonb) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT ''changed'''")
				db.run("ALTER ROLE NAME SET " + setting)
				target := db.target("events")
				target.Views = clicked(property("place", v1.WarehouseType_WAREHOUSE_TYPE_TEXT))
				send(t, executor, target, nil)
				release := db.Hold("events")
				time.AfterFunc(400*time.Millisecond, release)
				send(t, executor, target, nil, event(1, 1, with(`{"place":"Αθήνα \\ 'x'"}`)))
				db.answers(t, "SELECT id, place FROM NAME.message_clicked", `1|Αθήνα \ 'x'`)
				db.answers(t, "SELECT occurred_at AT TIME ZONE 'UTC' FROM NAME.events", "2026-03-04 05:06:07")
			})
		})
	}
}

func TestKeepsTheNewestOfTheSameRowInOneLoad(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 2, by(2)), event(1, 3, by(3)), event(1, 1, by(1)))
		db.answers(t, "SELECT id, version, contact_id FROM NAME.events", "1|3|3")
		// The same rows again write nothing.
		written := "SELECT ctid, xmin FROM NAME.events__internal"
		before, err := db.ask(db.admin, written)
		if err != nil {
			t.Fatal(err)
		}
		send(t, executor, db.target("events"), nil, event(1, 3, by(3)), event(1, 1, by(1)))
		db.answers(t, written, strings.Join(before[0], "|"))
	})
}

// A history that is sent again fills a column which the table did not have when the rows came first.
func TestFillsAColumnThatWasAdded(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		row := contact(1, func(row *v1.WarehouseContact) { row.City = proto.String("Athens") })
		target := db.target("contacts")
		target.Table.Columns = slices.DeleteFunc(target.GetTable().GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == "city" })
		fewer := proto.CloneOf(target)
		send(t, executor, target, nil, row)
		db.run("GRANT SELECT ON NAME.contacts TO pg_monitor")
		send(t, executor, db.target("contacts"), nil, row)
		db.answers(t, "SELECT id, city FROM NAME.contacts", "1|Athens")
		// A load with fewer columns takes none away, and neither does a table that is loaded anew with them.
		send(t, executor, fewer, nil, contact(2, nil))
		db.answers(t, "SELECT id, city FROM NAME.contacts ORDER BY id", "1|Athens", "2|null")
		fewer.Reload = &v1.WarehouseReload{Name: "anew", First: true, Last: true}
		send(t, executor, fewer, nil, contact(3, nil))
		fewer.Reload = &v1.WarehouseReload{Name: "anew"}
		swap(t, executor, fewer)
		db.answers(t, "SELECT id, city FROM NAME.contacts ORDER BY id", "3|null")
		db.answers(t, "SELECT has_table_privilege('pg_monitor', 'NAME.contacts', 'SELECT')", "t")
	})
}

// The table of a feed that stood before `source` became `created_via` in the contract.
func TestKeepsAColumnThatTheContractNoLongerHas(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		imported := func(row *v1.WarehouseContact) { row.CreatedVia = "import" }
		send(t, executor, db.target("contacts"), nil, contact(1, nil))
		// In lower case, for run puts the schema where it finds NAME.
		db.run("ALTER TABLE NAME.contacts__internal rename COLUMN created_via TO source")
		db.run("ALTER VIEW NAME.contacts rename COLUMN created_via TO source")
		const contacts = "SELECT id, source, created_via FROM NAME.contacts ORDER BY id"
		send(t, executor, db.target("contacts"), nil, contact(2, imported))
		db.answers(t, contacts, "1|api|null", "2|null|import")
		send(t, executor, db.target("contacts"), nil, contact(1, nil))
		db.answers(t, contacts, "1|api|api", "2|null|import")
		anew := db.beside(t, executor, "contacts", "anew", contact(1, nil), contact(2, imported))
		swap(t, executor, anew)
		db.answers(t, contacts, "1|null|api", "2|null|import")
	})
}

// A load of more rows and more removals than one statement takes.
func TestTakesALargeLoad(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		const count = 25_000
		rows := make([]*v1.WarehouseRow, count)
		for i := range rows {
			rows[i] = event(int64(i+1), 1, by(int64(i+1)))
		}
		send(t, executor, db.target("events"), nil, rows...)
		db.answers(t, "SELECT count(*), count(DISTINCT id) FROM NAME.events", "25000|25000")
		var removals []*v1.WarehouseRemoval
		for id := range int64(11_000) {
			removals = append(removals, removeRow(id+1), removeContact(count-id))
		}
		send(t, executor, db.target("events"), removals, rows[0])
		db.answers(t, "SELECT count(*), min(id), max(id) FROM NAME.events", "3001|1|14000")
	})
}

// analyst is somebody else who reads the feed and builds on it in a schema of their own.
func (d *feedDatabase) analyst() string {
	d.t.Helper()
	name := "analyst_" + d.schema
	d.run("CREATE ROLE analyst_NAME LOGIN PASSWORD '" + feedPassword + "'")
	d.run("CREATE SCHEMA reports_NAME AUTHORIZATION analyst_NAME")
	d.run("GRANT USAGE ON SCHEMA NAME TO analyst_NAME")
	d.t.Cleanup(func() {
		d.run("DROP OWNED BY analyst_NAME CASCADE")
		d.run("DROP ROLE analyst_NAME")
	})
	return name
}

// The views of a customer are not made again, asked about or in the way: they read the feed's own, which stays.
func TestKeepsWhatACustomerBuiltOnATable(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		target := db.target("events")
		target.Views = clicked()
		send(t, executor, target, nil, event(1, 1, nil))
		reader := db.analyst()
		// The analyst may read these two and nothing behind them.
		db.run("GRANT SELECT ON NAME.events, NAME.message_clicked TO analyst_NAME")
		conn := db.connect(reader)
		for _, statement := range []string{
			"CREATE VIEW reports_NAME.everything AS SELECT * FROM NAME.events",
			"CREATE VIEW reports_NAME.named (number, what) AS SELECT id, action FROM NAME.events WHERE NOT machine",
			"CREATE VIEW reports_NAME.clicks AS SELECT id FROM NAME.message_clicked",
			"CREATE MATERIALIZED VIEW reports_NAME.kept AS SELECT id, action FROM NAME.events",
			"CREATE UNIQUE INDEX ON reports_NAME.kept (id)",
		} {
			if _, err := db.ask(conn, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		// PostgreSQL has no foreign key to a view, so none is there to stop a swap.
		if _, err := db.ask(conn, "CREATE TABLE reports_NAME.notes (event_id bigint REFERENCES NAME.events (id))"); err == nil {
			t.Error("a foreign key to the Events was made")
		}
		for turn := range int64(3) {
			id := fmt.Sprint(turn + 2)
			swap(t, executor, db.beside(t, executor, "events", "anew-"+id, event(turn+2, 1, nil)))
			for query, want := range map[string]string{
				"SELECT id FROM NAME.events": id, "SELECT id FROM NAME.message_clicked": id, "SELECT id FROM reports_NAME.everything": id,
				"SELECT number, what FROM reports_NAME.named": id + "|message.clicked", "SELECT id FROM reports_NAME.clicks": id,
				// It has the rows of its last refresh, as always.
				"SELECT id FROM reports_NAME.kept": fmt.Sprint(turn + 1),
			} {
				db.answersTo(t, conn, query, want)
			}
			if _, err := db.ask(conn, "REFRESH MATERIALIZED VIEW CONCURRENTLY reports_NAME.kept"); err != nil {
				t.Error(err)
			}
			db.answersTo(t, conn, "SELECT id FROM reports_NAME.kept", id)
		}
	})
}

// A view of the feed whose columns change is made anew, with the grants it had, unless somebody's view reads it.
func TestChangesAViewWithItsGrants(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		text, whole := v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER
		target := db.target("events")
		target.Views = clicked(property("seats", text))
		send(t, executor, target, nil, event(1, 1, with(`{"seats":3}`)))
		db.analyst()
		db.run("GRANT SELECT ON NAME.message_clicked TO analyst_NAME WITH GRANT OPTION; GRANT SELECT ON NAME.message_clicked TO PUBLIC")
		grants := "SELECT relacl FROM pg_class WHERE oid = 'NAME.message_clicked'::regclass"
		before, err := db.ask(db.admin, grants)
		if err != nil {
			t.Fatal(err)
		}
		kind := "SELECT pg_typeof(seats) FROM NAME.message_clicked"
		db.run("CREATE VIEW reports_NAME.own AS SELECT seats FROM NAME.message_clicked")
		target.Views = clicked(property("seats", whole))
		send(t, executor, target, nil)
		db.answers(t, kind, "text")
		db.answers(t, "SELECT seats FROM reports_NAME.own", "3")
		db.run("DROP VIEW reports_NAME.own")
		send(t, executor, target, nil)
		db.answers(t, kind, "bigint")
		db.answers(t, grants, before[0][0])
	})
}

// A report reads the Events for longer than a call lasts. The swap does not get in, says so, and between its tries
// lets other readers pass. The next one gets in when the report is over.
func TestSwapsUnderReaders(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		target := db.beside(t, executor, "events", "anew", event(2, 1, nil))
		report := db.connect("")
		read := func() { db.answersTo(t, report, "BEGIN; SELECT id FROM NAME.events", "1") }
		read()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			response, err := executor.SwapWarehouseTable(ctx, target)
			if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
				t.Errorf("a swap under a long report answers %v, %v", response, err)
			}
		}()
		time.Sleep(300 * time.Millisecond)
		began := time.Now()
		db.answers(t, "SELECT id FROM NAME.events", "1")
		if waited := time.Since(began); waited > 2*time.Second {
			t.Errorf("a reader waited %s behind the swap", waited)
		}
		<-answered
		db.answers(t, "SELECT id FROM NAME.events", "1")

		time.AfterFunc(1500*time.Millisecond, func() { _, _ = db.ask(report, "COMMIT") })
		swap(t, executor, target)
		db.answers(t, "SELECT id FROM NAME.events", "2")
	})
}

// Whatever stands under a name that the feed uses for itself is left alone, a type included.
func TestRefusesWhatHasOneOfItsNames(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		for _, made := range []string{"TABLE NAME.tags (id int)", "TABLE NAME.tags__internal (id int)", "TABLE NAME.tags__new (id int)", "SEQUENCE NAME.tags", "TYPE NAME.tags AS ENUM ('a')"} {
			db.run("CREATE " + made)
			response, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, nil)
			if err != nil || !response.GetForeignTable() {
				t.Errorf("a load beside the %s answers %v, %v", made, response, err)
			}
			if got := checkFeed(t, executor, db.credentials); !slices.Equal(got.GetForeignTables(), []string{"tags"}) {
				t.Errorf("the check beside the %s says %v", made, got)
			}
			words := strings.Fields(made)
			db.run("DROP " + words[0] + " " + words[1])
		}
	})
}

// A value that PostgreSQL refuses would fail the load, and the feed would stand still.
func TestTakesEveryValue(t *testing.T) {
	deep := strings.Repeat(`{"a":[`, 4999) + "1" + strings.Repeat(`]}`, 4999)
	long := "0." + strings.Repeat("1", 20_000)
	for name, c := range map[string]struct{ given, want string }{
		"64 bits and more":      {`{"a":9223372036854775807,"b":36893488147419103232}`, `{"a":9223372036854775807,"b":36893488147419103232}`},
		"past a double":         {`{"a":1e400,"b":[-1E+400]}`, `{"a":"1e400","b":["-1E+400"]}`},
		"below a double":        {`{"a":1e-400,"b":-1e-20000}`, `{"a":0,"b":0}`},
		"the edges of a double": {`{"a":5e-324,"b":1.7976931348623157e308}`, ``},
		"a long number":         {`{"a":` + long + `}`, `{"a":0.1111111111111111}`},
		"a zero byte":           {`{"a":"x\u0000y","b\u0000":1}`, `{"a":"x\ufffdy","b\ufffd":1}`},
		"a written zero byte":   {`{"a":"x\\u0000y"}`, `{"a":"x\\u0000y"}`},
		"half a surrogate pair": {`{"a":"x\ud800y","\udfff":1}`, `{"a":"x\ufffdy","\ufffd":1}`},
		"a surrogate pair":      {`{"a":"\ud83d\ude00"}`, `{"a":"😀"}`},
		"a key twice":           {`{"a":1,"a":2}`, `{"a":2}`},
		"keys of all kinds":     {`{"":1,"a.b":2,"a":{"b":3},"c":null,"d":{}}`, `{"":1,"a.b":2,"a":{"b":3},"c":null,"d":{}}`},
		"deep":                  {deep, deep},
		"HTML":                  {`{"a":"<b>&","n":1e2}`, `{"a":"<b>&","n":100}`},
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				order := &v1.WarehouseOrder{Id: 1, Currency: "EUR", Lines: []string{c.given, `{}`}}
				target := db.target("events")
				target.Views = clicked(property("a", v1.WarehouseType_WAREHOUSE_TYPE_NUMBER))
				send(t, executor, target, nil, event(1, 1, with(c.given)))
				send(t, executor, db.target("contacts"), nil, contact(1, func(row *v1.WarehouseContact) { row.CustomFields = c.given }))
				send(t, executor, db.target("orders"), nil, &v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: order}})
				if got := db.Rows("message_clicked"); len(got) != 1 {
					t.Errorf("the view shows %v", got)
				}
				if c.want == "" {
					return
				}
				for _, got := range []json.RawMessage{
					db.Rows("events")[0]["properties"].(json.RawMessage), db.Rows("contacts")[0]["custom_fields"].(json.RawMessage),
					db.Rows("orders")[0]["lines"].([]json.RawMessage)[0],
				} {
					if !same(t, got, c.want) {
						t.Errorf("%.200s is held as %.200s, want %.200s", c.given, got, c.want)
					}
				}
			})
		})
	}
	t.Run("texts and times", func(t *testing.T) {
		eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
			date := func(text, name string, created time.Time) func(*v1.WarehouseContact) {
				return func(row *v1.WarehouseContact) {
					row.Birthday, row.FirstName, row.CreatedAt = proto.String(text), proto.String(name), timestamppb.New(created)
				}
			}
			send(t, executor, db.target("contacts"), nil,
				contact(1, date("0001-01-01", "a\x00b", time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC))),
				contact(2, date("9999-12-31", "", time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC))))
			db.answers(t, "SELECT birthday, first_name, created_at AT TIME ZONE 'UTC' FROM NAME.contacts ORDER BY id",
				"0001-01-01|a\uFFFDb|0001-01-01 00:00:00", "9999-12-31||9999-12-31 23:59:59.999999")
		})
	})
}

// same compares numbers by their digits.
func same(t testing.TB, got json.RawMessage, want string) bool {
	t.Helper()
	read := func(text string) (value any) {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	return reflect.DeepEqual(read(string(got)), read(want))
}

// Each value either reads as its type or as nothing. None fails the query, which a cast alone would.
func TestReadsAPropertyOfAnyValue(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		type values map[string]string
		for kind, cases := range map[v1.WarehouseType]values{
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER: {
				`9223372036854775807`: "9223372036854775807", `-9223372036854775808`: "-9223372036854775808", `9223372036854775808`: "null", `1e3`: "1000",
				`1.5`: "null", `"1"`: "null", `1e300`: "null",
			},
			v1.WarehouseType_WAREHOUSE_TYPE_NUMBER: {`18446744073709551616`: "1.8446744073709552e+19", `-0.0`: "0", `5e-324`: "5e-324", `"1"`: "null"},
			v1.WarehouseType_WAREHOUSE_TYPE_TEXT:   {`1.50`: "1.50", `""`: "", `[]`: "null"},
			v1.WarehouseType_WAREHOUSE_TYPE_DATE: {
				`"2024-02-29"`: "2024-02-29", `"2026-02-29"`: "null", `"1900-02-29"`: "null", `"2000-02-29"`: "2000-02-29", `"2026-04-31"`: "null",
				`"2026-13-01"`: "null", `"0000-01-01"`: "null", `"0001-01-01"`: "0001-01-01", `"9999-12-31"`: "9999-12-31", `"2026-1-1"`: "null",
				`"2026-03-04 "`: "null", `"2026-03-04\n"`: "null", `"infinity"`: "null", `"today"`: "null",
			},
			v1.WarehouseType_WAREHOUSE_TYPE_TIME: {
				`"2026-03-04T05:06:07Z"`: "2026-03-04 05:06:07+00", `"2026-03-04t05:06:07.1239999z"`: "2026-03-04 05:06:07.123999+00",
				`"2026-03-04T05:06:60Z"`: "2026-03-04 05:07:00+00", `"2026-03-04T23:59:60.9Z"`: "null", `"2026-03-04T23:59:60.0Z"`: "2026-03-05 00:00:00+00", `"2026-03-04T05:06:07-15:59"`: "2026-03-04 21:05:07+00", `"2026-03-04T05:06:07+16:00"`: "null",
				`"2026-03-04T24:00:00Z"`: "null", `"2026-02-30T05:06:07Z"`: "null", `"2026-03-04T05:06:07"`: "null", `"2026-03-04 05:06:07Z"`: "null",
				`"9999-12-31T23:59:59.9999999Z"`: "9999-12-31 23:59:59.999999+00", `"now"`: "null",
			},
			v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL: {`"-1.50"`: "-1.50", `"1.1234567891"`: "null", `"NaN"`: "null", `"1e5"`: "null", `1.5`: "null"},
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST: {
				`[3,1,2]`: "{3,1,2}", `[1,null]`: "{}", `[1,"a"]`: "{}", `[1.5]`: "{}", `[[1]]`: "{}", `[9223372036854775808]`: "{}", `{"a":1}`: "{}",
			},
			v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST: {`[{"b":1},{}]`: `[{"b": 1}, {}]`, `[{},null]`: "[]", `[[{}]]`: "[]", `{"a":1}`: "[]"},
			v1.WarehouseType_WAREHOUSE_TYPE_JSON:      {`{"b":1}`: `{"b": 1}`, `[{}]`: "{}", `"{}"`: "{}"},
		} {
			target := db.target("events")
			target.Views = clicked(property("value", kind))
			var rows []*v1.WarehouseRow
			var want []string
			for given, shown := range cases {
				id := int64(len(rows) + 1)
				rows, want = append(rows, event(id, int64(kind), with(`{"value":`+given+`}`))), append(want, given+" "+shown)
			}
			send(t, executor, target, []*v1.WarehouseRemoval{}, rows...)
			lines, err := db.ask(db.admin, "SET TimeZone = 'UTC'; SELECT value FROM NAME.message_clicked ORDER BY id")
			if err != nil {
				t.Errorf("%s: %v", kind, err)
			}
			for i, line := range lines[:min(len(lines), len(want))] {
				if given, _, _ := strings.Cut(want[i], " "); !strings.HasSuffix(want[i], " "+line[0]) {
					t.Errorf("%s %s shows %q, want %q", kind, given, line[0], want[i])
				}
			}
			db.run("DROP TABLE NAME.events__internal CASCADE")
		}
	})
}

// The plan of a query over a view goes by the indexes of the table behind it.
func TestReadsAPartOfTheEventsByAnIndex(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		target := db.target("events")
		target.Views = clicked(property("url", v1.WarehouseType_WAREHOUSE_TYPE_TEXT))
		target.Views[0].Columns = []string{"id", "occurred_at", "contact_id"}
		rows := make([]*v1.WarehouseRow, 20_000)
		for i := range rows {
			rows[i] = event(int64(i+1), 1, func(row *v1.WarehouseEvent) {
				row.Action = []string{"message.clicked", "message.sent"}[i%2]
				row.ContactId, row.OccurredAt = proto.Int64(int64(i%2000)), timestamppb.New(morning.Add(time.Duration(i)*time.Minute))
			})
		}
		send(t, executor, target, nil, rows...)
		swap(t, executor, db.beside(t, executor, "events", "anew", rows...))
		db.run("ANALYZE NAME.events__internal")
		for _, query := range []string{
			"SELECT url FROM NAME.message_clicked WHERE occurred_at >= '2026-03-05' AND occurred_at < '2026-03-06'",
			"SELECT count(*) FROM NAME.events WHERE action = 'message.sent' AND occurred_at >= '2026-03-05' AND occurred_at < '2026-03-06'",
			"SELECT action FROM NAME.events WHERE contact_id = 7 ORDER BY occurred_at",
		} {
			plan, err := db.ask(db.admin, "EXPLAIN "+query)
			if err != nil {
				t.Fatal(err)
			}
			if text := fmt.Sprint(plan); !strings.Contains(text, "Index") || strings.Contains(text, "Seq Scan") {
				t.Errorf("%s reads by %s", query, text)
			}
		}
	})
}

// A table that somebody changed is not repaired and not waited for, and the answer has nothing of the rows.
func TestSaysThatATableWasChanged(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("tags"), nil)
		db.run("ALTER TABLE NAME.tags__internal ADD CHECK (name <> 'ann@example.com')")
		row := &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: 1, Name: "ann@example.com"}}}
		response, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, listOf([]*v1.WarehouseRow{row}))
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED || strings.Contains(fmt.Sprint(response, err), "ann@") {
			t.Errorf("a load answers %v, %v", response, err)
		}
	})
}

// A swap drops the table behind the view and nothing of the customer's with it.
func TestDropsNothingThatReadsTheTableBehindTheView(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		db.run("CREATE VIEW NAME.own AS SELECT id FROM NAME.events__internal")
		target := db.beside(t, executor, "events", "anew", event(2, 1, nil))
		response, err := executor.SwapWarehouseTable(t.Context(), target)
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Errorf("a swap answers %v, %v", response, err)
		}
		db.answers(t, "SELECT id FROM NAME.own UNION ALL SELECT id FROM NAME.events", "1", "1")
		db.run("DROP VIEW NAME.own")
		swap(t, executor, target)
		db.answers(t, "SELECT id FROM NAME.events", "2")
	})
}

func TestEndsWithTheErrorOfItsCaller(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		broken := errors.New("the rows could not be read")
		_, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, func(yield func(*v1.WarehouseRow, error) bool) { yield(nil, broken) })
		if !errors.Is(err, broken) {
			t.Errorf("a load answers %v", err)
		}
	})
}

// A table that the user may not read or write stands all the same: taken for a dropped one, it would have the whole
// history sent again.
func TestTakesNoLostGrantForADroppedTable(t *testing.T) {
	for name, revoked := range map[string]string{
		"on the table":      "REVOKE ALL ON NAME.events__internal, NAME.events__new FROM NAME",
		"on the schema":     "ALTER SCHEMA NAME OWNER TO CURRENT_USER; REVOKE ALL ON SCHEMA NAME FROM NAME",
		"of the owner":      "ALTER TABLE NAME.events__internal OWNER TO CURRENT_USER; ALTER TABLE NAME.events__new OWNER TO CURRENT_USER",
		"to make something": "ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE ON SCHEMA NAME TO NAME",
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				send(t, executor, db.target("events"), nil, event(1, 1, nil))
				full := db.beside(t, executor, "events", "anew", event(2, 1, nil))
				db.run(revoked)
				denied := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
				if name != "to make something" {
					part, continued := db.target("events"), db.target("events")
					part.Reload, continued.Continues = full.GetReload(), true
					// One that is no part of the load anew ends it, and so comes last.
					for _, target := range []*v1.WarehouseTableTarget{part, continued, db.target("events")} {
						response, err := executor.LoadWarehouseTable(t.Context(), target, nil, listOf([]*v1.WarehouseRow{event(3, 1, nil)}))
						if err != nil || !proto.Equal(response, &v1.LoadWarehouseTableResponse{Issue: denied}) {
							t.Errorf("a load answers %v, %v", response, err)
						}
					}
				}
				if name == "to make something" {
					response, err := executor.SwapWarehouseTable(t.Context(), full)
					if err != nil || !proto.Equal(response, &v1.SwapWarehouseTableResponse{Issue: denied}) {
						t.Errorf("a swap answers %v, %v", response, err)
					}
				}
				db.answers(t, "SELECT id FROM NAME.events__internal", "1")
				db.run("ALTER SCHEMA NAME OWNER TO NAME; ALTER TABLE NAME.events__internal OWNER TO NAME; ALTER TABLE IF EXISTS NAME.events__new OWNER TO NAME; GRANT ALL ON NAME.events__internal TO NAME; GRANT ALL ON SCHEMA NAME TO NAME")
				continued := db.target("events")
				continued.Continues = true
				send(t, executor, continued, nil, event(3, 1, nil))
				db.answers(t, "SELECT id FROM NAME.events ORDER BY id", "1", "3")
			})
		})
	}
}

func TestNamesTheSettingToChange(t *testing.T) {
	certificate, pemText := selfSignedFrom(t, time.Now().Add(-time.Hour))
	expired, expiredText := selfSignedFrom(t, time.Now().Add(-3*time.Hour))
	common, namelessText := signed(t, &x509.Certificate{Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)})
	nameless := server{certificate: &common, answer: refusal("3D000")}
	secured, late := server{certificate: &certificate, answer: refusal("3D000")}, server{certificate: &expired, answer: refusal("3D000")}
	for name, c := range map[string]struct {
		server server
		change map[string]string
		want   string
	}{
		"the authority is unknown":      {secured, nil, "caCertificate"},
		"the authority cannot be read":  {secured, map[string]string{"caCertificate": "example"}, "caCertificate"},
		"the certificate has expired":   {late, map[string]string{"caCertificate": expiredText}, ""},
		"the host has another name":     {secured, map[string]string{"caCertificate": pemText, "host": "localhost"}, "host"},
		"the host does not exist":       {secured, map[string]string{"host": "db.example.invalid"}, "host"},
		"the database does not exist":   {secured, map[string]string{"caCertificate": pemText}, "database"},
		"the certificate names no host": {nameless, map[string]string{"caCertificate": namelessText}, ""},
		"the pooler takes no transaction": {server{answer: []pgproto3.BackendMessage{&pgproto3.ErrorResponse{
			Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "08P01", Message: "transaction blocks not allowed in statement pooling mode",
		}}}, map[string]string{"tls": "disable"}, ""},
		"the server does not take TLS": {server{answer: refusal("3D000")}, nil, "tls"},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := c.server.listen(t)
			credentials["tls"] = "verify"
			maps.Copy(credentials, c.change)
			each(t, true, func(t *testing.T, executor integrations.Executor) {
				want := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: c.want}
				if report := check(t, executor, credentials); !proto.Equal(report.GetIssue(), want) {
					t.Errorf("the check answers %v, want %v", report, want)
				}
			})
		})
	}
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
func guide(t testing.TB, db *feedDatabase) []string {
	t.Helper()
	text, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, block := range strings.Split(string(text), "```sql\n")[1:] {
		block, _, _ = strings.Cut(block, "```")
		block = regexp.MustCompile(`\b(sync|analyst)\b`).ReplaceAllString(block, "${1}_"+db.schema)
		blocks = append(blocks, regexp.MustCompile(`\b(SCHEMA )?feed\b`).ReplaceAllString(block, "${1}"+db.schema))
	}
	return blocks
}

// The whole of the README, with its users and their rights, over a load, a table loaded anew and a second load.
func TestDoesWhatTheGuideSays(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		blocks := guide(t, db)
		if len(blocks) != 11 {
			t.Fatalf("the guide has %d blocks", len(blocks))
		}
		db.run("DROP SCHEMA NAME")
		db.run(blocks[0])
		db.run(blocks[1])
		t.Cleanup(func() {
			for _, user := range []string{"sync_NAME", "analyst_NAME"} {
				db.run("DROP OWNED BY " + user + " CASCADE")
				db.run("DROP ROLE " + user)
			}
		})
		if _, err := db.ask(db.connect("sync_"+db.schema), blocks[2]); err != nil {
			t.Fatal(err)
		}
		db.credentials["username"] = "sync_" + db.schema
		if got := checkFeed(t, executor, db.credentials); got.GetAvailability() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Fatalf("the check says %v", got)
		}

		next := morning.Add(24 * time.Hour)
		click := func(id, person, broadcast int64, at time.Time, machine bool) *v1.WarehouseRow {
			return event(id, 1, func(row *v1.WarehouseEvent) {
				row.ContactId, row.BroadcastId, row.OccurredAt, row.Machine = proto.Int64(person), proto.Int64(broadcast), timestamppb.New(at), machine
				row.Channel = proto.String("email")
			})
		}
		person := func(id int64, email string, tags ...int64) *v1.WarehouseRow {
			return contact(id, func(row *v1.WarehouseContact) { row.Email, row.TagIds = proto.String(email), tags })
		}
		order := func(id int64, lines ...string) *v1.WarehouseRow {
			return &v1.WarehouseRow{Row: &v1.WarehouseRow_Order{Order: &v1.WarehouseOrder{Id: id, Version: 1, Currency: "EUR", Lines: lines}}}
		}
		movement := func(id int64, currency, amount string, at time.Time) *v1.WarehouseRow {
			return &v1.WarehouseRow{Row: &v1.WarehouseRow_OrderMovement{OrderMovement: &v1.WarehouseOrderMovement{
				Id: id, Version: 1, OrderId: 1, Currency: currency, Amount: amount, OccurredAt: timestamppb.New(at),
			}}}
		}
		broadcast := func(id int64, name string) *v1.WarehouseRow {
			return &v1.WarehouseRow{Row: &v1.WarehouseRow_Broadcast{Broadcast: &v1.WarehouseBroadcast{Id: id, Version: 1, Name: name}}}
		}
		tag := func(id int64, name string) *v1.WarehouseRow {
			return &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: id, Version: 1, Name: name}}}
		}
		rows := map[string][]*v1.WarehouseRow{
			"events":   {click(1, 1, 1, morning, false), click(2, 2, 1, morning, false), click(3, 1, 2, next, false), click(4, 3, 2, morning, true)},
			"contacts": {person(1, "ann@example.com", 1, 2), person(2, "ben@example.com", 1), person(3, "eve@example.com")},
			"orders":   {order(1, `{"name":"Tea"}`, `{"name":"Cup"}`), order(2, `{"name":"Tea"}`)},
			"order_movements": {
				movement(1, "EUR", "10.10", morning), movement(2, "EUR", "-0.2", morning), movement(3, "JPY", "500", morning), movement(4, "EUR", "5", next),
			},
			"broadcasts": {broadcast(1, "Spring"), broadcast(2, "Summer")}, "automations": nil, "tags": {tag(1, "vip"), tag(2, "new")},
			"ad_spend": {spend(1, "1", "Spring", "10.10"), spend(2, "", "Spring", "5"), spend(3, "", "Poster", "3")},
		}
		analyst := db.connect("analyst_" + db.schema)
		defer func() {
			db.answersTo(t, analyst, "BEGIN; SELECT count(*) FROM NAME.events", "4")
			if lines, err := db.ask(db.admin, blocks[10]); err != nil || len(lines) != 1 || lines[0][1] != "analyst_"+db.schema {
				t.Errorf("who reads the Events is %v, %v", lines, err)
			}
		}()
		target := db.target("ad_spend")
		target.Views = campaignSpend()
		send(t, executor, target, nil)
		for turn := range 3 {
			for table, given := range rows {
				if turn == 1 {
					swap(t, executor, db.beside(t, executor, table, "anew", given...))
				} else {
					send(t, executor, db.target(table), nil, given...)
				}
			}
			for i, want := range [][]string{
				{"2026-03-04|EUR|9.90", "2026-03-04|JPY|500", "2026-03-05|EUR|5"},
				{"Spring|2", "Summer|1"},
				{"2026-03-04 05:06:07+00|message.clicked|email|{}", "2026-03-05 05:06:07+00|message.clicked|email|{}"},
				{"Tea|2", "Cup|1"},
				{"vip|2", "new|1"},
				{"1|t|EUR|15.10", "Poster|f|EUR|3"},
			} {
				db.answersTo(t, analyst, "SET TimeZone TO 'UTC'; SET search_path TO NAME; "+blocks[3+i], want...)
			}
		}
	})
}

// The network goes away while the swap keeps readers out. The server hears nothing of it, and lets them in after
// seconds, not when the call would have ended.
func TestKeepsReadersOutForSecondsOnly(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		target := db.beside(t, executor, "events", "anew", event(2, 1, nil))
		locked := false
		target.Account.Access = integrations.ByCredentials(db.through(func(sent []byte) ([]byte, bool) {
			if locked {
				return nil, false
			}
			locked = bytes.Contains(sent, []byte("LOCK TABLE"))
			return sent, true
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		if response, err := executor.SwapWarehouseTable(ctx, target); err == nil {
			t.Errorf("a swap that broke off answers %v", response)
		}
		began := time.Now()
		db.answers(t, "SELECT id FROM NAME.events", "1")
		if waited := time.Since(began); waited > 8*time.Second {
			t.Errorf("a reader waited %s", waited)
		}
	})
}

// A person who was erased does not wait for a report, nor for a view that a customer built.
func TestRemovesBeforeItChangesAnything(t *testing.T) {
	text, whole := v1.WarehouseType_WAREHOUSE_TYPE_TEXT, v1.WarehouseType_WAREHOUSE_TYPE_INTEGER
	fewer := func(target *v1.WarehouseTableTarget) {
		target.Table.Columns = slices.DeleteFunc(target.GetTable().GetColumns(), func(column *v1.WarehouseColumn) bool { return column.GetName() == "channel" })
	}
	for name, c := range map[string]struct {
		before func(*v1.WarehouseTableTarget)
		own    string
		report string
		after  []*v1.WarehouseViewProperty
		want   v1.IssueKind
		shows  []string
	}{
		"a view that is read gains a column": {
			report: "message_clicked", after: []*v1.WarehouseViewProperty{property("seats", text), property("more", text)},
			shows: []string{"SELECT seats, more FROM NAME.message_clicked", "3|null"},
		},
		"a view that the customer's view reads changes a type": {
			own: "CREATE VIEW NAME.own AS SELECT seats FROM NAME.message_clicked", report: "own", after: []*v1.WarehouseViewProperty{property("seats", whole)},
			shows: []string{"SELECT pg_typeof(seats), seats FROM NAME.message_clicked", "text|3"},
		},
		"the table gains a column": {
			before: fewer, report: "events", after: []*v1.WarehouseViewProperty{property("seats", text)}, want: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				target := db.target("events")
				target.Views = clicked(property("seats", text))
				if c.before != nil {
					c.before(target)
				}
				send(t, executor, target, nil, event(1, 1, by(10)))
				if c.own != "" {
					db.run(c.own)
				}
				report := db.connect("")
				db.answersTo(t, report, "BEGIN; SELECT count(*) FROM NAME."+c.report, "1")

				target = db.target("events")
				target.Views = clicked(c.after...)
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				later := event(2, 1, with(`{"seats":3}`))
				response, err := executor.LoadWarehouseTable(ctx, target, listOf([]*v1.WarehouseRemoval{removeContact(10)}), listOf([]*v1.WarehouseRow{later}))
				if err != nil || response.GetIssue().GetKind() != c.want {
					t.Errorf("a load under a report answers %v, %v", response, err)
				}
				db.answers(t, "SELECT count(*) FROM NAME.events WHERE id = 1", "0")

				db.answersTo(t, report, "ROLLBACK")
				send(t, executor, target, nil, later)
				db.answers(t, "SELECT id FROM NAME.events", "2")
				if c.shows != nil {
					db.answers(t, c.shows[0], c.shows[1:]...)
				}
			})
		})
	}
}

// A view that is as it should be costs a load nothing, however far the server is.
func TestAsksOnceForAllViews(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		sent := func(views int) int {
			target := db.target("events")
			for i := range views {
				target.Views = append(target.Views, &v1.WarehouseView{Name: fmt.Sprintf("view_%d", i), Action: "message.clicked", Columns: []string{"id"}})
			}
			send(t, executor, target, nil)
			messages := 0
			target.Account.Access = integrations.ByCredentials(db.through(func(sent []byte) ([]byte, bool) { messages++; return sent, true }))
			send(t, executor, target, nil, event(1, 1, nil))
			return messages
		}
		// The network may part a message in two.
		if none, many := sent(0), sent(20); many > none+10 {
			t.Errorf("a load sends %d messages with no view and %d with 20", none, many)
		}
	})
}

// Somebody who may use the rights of the feed's user is not that user: what they make belongs to them, and the
// views in front of it would no longer be allowed to read it.
func TestSwapsForTheOwnerAlone(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil))
		analyst := db.connect(db.analyst())
		db.run("GRANT SELECT ON NAME.events TO analyst_NAME")
		db.run("CREATE ROLE next_NAME LOGIN PASSWORD '" + feedPassword + "'; GRANT NAME TO next_NAME")
		t.Cleanup(func() { db.run("DROP OWNED BY next_NAME CASCADE; DROP ROLE next_NAME") })
		db.credentials["username"] = "next_" + db.schema
		target := db.beside(t, executor, "events", "anew", event(2, 1, nil))
		response, err := executor.SwapWarehouseTable(t.Context(), target)
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("a swap by another user answers %v, %v", response, err)
		}
		db.answersTo(t, analyst, "SELECT id FROM NAME.events", "1")
		// As the guide says.
		db.run("REASSIGN OWNED BY NAME TO next_NAME")
		swap(t, executor, target)
		db.answersTo(t, analyst, "SELECT id FROM NAME.events", "2")
	})
}

// A server that takes no writes for a while, as in a failover, needs nobody to act.
func TestWaitsForAServerThatTakesNoWrites(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		target := db.beside(t, executor, "tags", "anew")
		db.run("ALTER ROLE NAME SET default_transaction_read_only = on")
		load, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, nil)
		if err != nil || load.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			t.Errorf("a load answers %v, %v", load, err)
		}
		response, err := executor.SwapWarehouseTable(t.Context(), target)
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			t.Errorf("a swap answers %v, %v", response, err)
		}
	})
}

// Who may read a view, which columns of it and with whose rights stays as the customer left it.
func TestKeepsRightsAndOptionsOfAView(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		db.analyst()
		if _, err := db.ask(db.connect(db.schema), "ALTER DEFAULT PRIVILEGES IN SCHEMA NAME GRANT SELECT ON TABLES TO analyst_NAME"); err != nil {
			t.Fatal(err)
		}
		target := db.target("events")
		target.Views = clicked(property("seats", v1.WarehouseType_WAREHOUSE_TYPE_TEXT))
		send(t, executor, target, nil, event(1, 1, with(`{"seats":3}`)))
		db.run("REVOKE SELECT ON NAME.message_clicked FROM analyst_NAME; GRANT SELECT (id) ON NAME.message_clicked TO analyst_NAME WITH GRANT OPTION")
		db.run("ALTER VIEW NAME.message_clicked SET (security_barrier = true); ALTER VIEW NAME.events SET (security_barrier = true, security_invoker = true)")
		db.run("GRANT SELECT (id) ON NAME.events TO PUBLIC; GRANT SELECT (id) ON NAME.events__internal TO PUBLIC")
		held := func() string {
			t.Helper()
			lines, err := db.ask(db.admin, `SELECT relname, reloptions, has_table_privilege('analyst_NAME', oid, 'SELECT'), has_column_privilege('analyst_NAME', oid, 'id', 'SELECT WITH GRANT OPTION'),
				(SELECT array_agg(attname || attacl::text ORDER BY attnum) FROM pg_attribute WHERE attrelid = c.oid AND attacl IS NOT NULL)
				FROM pg_class c WHERE relnamespace = 'NAME'::regnamespace AND relkind IN ('r', 'v') ORDER BY relname`)
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(lines)
		}
		before := held()
		target.Views = clicked(property("seats", v1.WarehouseType_WAREHOUSE_TYPE_INTEGER))
		send(t, executor, target, nil)
		db.answers(t, "SELECT pg_typeof(seats) FROM NAME.message_clicked", "bigint")
		swap(t, executor, db.beside(t, executor, "events", "anew", event(2, 1, nil)))
		db.answers(t, "SELECT id FROM NAME.events", "2")
		if after := held(); after != before {
			t.Errorf("the rights are\n%s\nand were\n%s", after, before)
		}
	})
}

// A row that the table refused would be sent again for ever, and with it all that comes after.
func TestTakesARowThatFitsNoIndexAndNoCalendar(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		// It does not compress, as a long text of one letter would.
		long := strings.Builder{}
		for long.Len() < 20_000 {
			long.WriteString(rand.Text() + "é")
		}
		action := func(row *v1.WarehouseEvent) { row.Action = long.String() }
		target := db.target("events")
		target.Views = clicked()
		target.Views[0].Action = long.String()
		send(t, executor, target, nil, event(1, 1, action))
		db.answers(t, "SELECT id, octet_length(action) BETWEEN 1900 AND 2000, starts_with('"+long.String()+"', action) FROM NAME.events", "1|t|t")
		db.answers(t, "SELECT id FROM NAME.message_clicked", "1")
		send(t, executor, db.target("contacts"), nil, contact(1, func(row *v1.WarehouseContact) { row.Birthday = proto.String("0000-02-29") }))
		db.answers(t, "SELECT id, birthday FROM NAME.contacts", "1|null")
	})
}

// Somebody else who may make tables in the schema copies the mark. What the feed wrote there would be theirs, and a
// trigger of theirs would run as the feed's user.
func TestWritesToNoTableOfSomebodyElse(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("tags"), nil)
		mark, err := db.ask(db.admin, "SELECT obj_description('NAME.tags__internal'::regclass)")
		if err != nil {
			t.Fatal(err)
		}
		db.run("DROP TABLE NAME.tags__internal CASCADE")
		other := db.connect(db.analyst())
		db.run("GRANT CREATE ON SCHEMA NAME TO analyst_NAME")
		for _, statement := range []string{
			"CREATE TABLE NAME.tags__internal (id bigint PRIMARY KEY, version bigint, name text)", "COMMENT ON TABLE NAME.tags__internal IS '" + mark[0][0] + "'",
			"GRANT ALL ON NAME.tags__internal TO PUBLIC",
		} {
			if _, err := db.ask(other, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		row := &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: 1, Name: "vip"}}}
		response, err := executor.LoadWarehouseTable(t.Context(), db.target("tags"), nil, listOf([]*v1.WarehouseRow{row}))
		if err != nil || response.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED {
			t.Errorf("a load answers %v, %v", response, err)
		}
		db.answers(t, "SELECT count(*) FROM NAME.tags__internal", "0")
		if got := checkFeed(t, executor, db.credentials); !slices.Equal(got.GetMissingRights(), []string{"OWNER"}) {
			t.Errorf("the check says %v", got)
		}
	})
}

// The policies of a table go with it, and a swap that did without them would show a reader what they were kept from.
func TestSwapsNoTableWithRowSecurity(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		send(t, executor, db.target("events"), nil, event(1, 1, nil), event(2, 1, nil))
		analyst := db.connect(db.analyst())
		db.run("ALTER VIEW NAME.events SET (security_invoker = true); GRANT SELECT ON NAME.events, NAME.events__internal TO analyst_NAME")
		db.run("ALTER TABLE NAME.events__internal ENABLE ROW LEVEL SECURITY; CREATE POLICY one ON NAME.events__internal FOR SELECT TO analyst_NAME USING (id = 1)")
		seen := "SELECT id FROM NAME.events ORDER BY id"
		db.answersTo(t, analyst, seen, "1")
		target := db.beside(t, executor, "events", "anew", event(1, 1, nil), event(2, 1, nil), event(3, 1, nil))
		stood := db.Tables()
		response, err := executor.SwapWarehouseTable(t.Context(), target)
		setup := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		if err != nil || !proto.Equal(response, &v1.SwapWarehouseTableResponse{Issue: setup}) {
			t.Errorf("a swap answers %v, %v", response, err)
		}
		db.answersTo(t, analyst, seen, "1")
		db.answers(t, seen, "1", "2")
		if got := db.Tables(); !slices.Equal(got, stood) {
			t.Errorf("the refused swap left %v, want %v", got, stood)
		}
		if got := checkFeed(t, executor, db.credentials); got.GetAvailability() != v1.CheckState_CHECK_STATE_UNAVAILABLE || !proto.Equal(got.GetIssue(), setup) || got.GetForeignTables() != nil {
			t.Errorf("the check says %v", got)
		}
		db.run("ALTER TABLE NAME.events__internal DISABLE ROW LEVEL SECURITY")
		swap(t, executor, target)
		db.answers(t, seen, "1", "2", "3")
	})
}
