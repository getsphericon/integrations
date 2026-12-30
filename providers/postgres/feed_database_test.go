package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// feedDatabase is an empty schema of a real server, whose owner is the feed's user and nothing more.
type feedDatabase struct {
	t           testing.TB
	address     *url.URL
	schema      string
	credentials map[string]string
	// admin is a connection of the server's own user.
	admin *pgx.Conn
}

const feedPassword = "example-password"

// newFeedDatabase makes a schema and a user of the same name on the server of POSTGRES_TEST_URL, and drops both
// with the test.
func newFeedDatabase(t testing.TB) *feedDatabase {
	t.Helper()
	raw := os.Getenv("POSTGRES_TEST_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("POSTGRES_TEST_URL is not set")
		}
		t.Skip("POSTGRES_TEST_URL is not set")
	}
	address, err := url.Parse(raw)
	if err != nil {
		t.Fatal("POSTGRES_TEST_URL is not a URL")
	}
	db := &feedDatabase{t: t, address: address, schema: "feed_" + strings.ToLower(rand.Text())}
	db.admin = db.connect("")
	db.credentials = map[string]string{
		"host": address.Hostname(), "port": address.Port(), "database": strings.TrimPrefix(address.Path, "/"),
		"username": db.schema, "password": feedPassword, "tls": "disable", "schema": db.schema,
	}
	db.run("CREATE ROLE NAME LOGIN PASSWORD '" + feedPassword + "'")
	t.Cleanup(func() {
		db.run("DROP SCHEMA IF EXISTS NAME CASCADE")
		db.run("DROP OWNED BY NAME")
		db.run("DROP ROLE NAME")
	})
	db.run("CREATE SCHEMA NAME AUTHORIZATION NAME")
	return db
}

// connect opens a connection of its own, of the server's user or of another one.
func (d *feedDatabase) connect(user string) *pgx.Conn {
	d.t.Helper()
	address := *d.address
	if user != "" {
		address.User = url.UserPassword(user, feedPassword)
	}
	conn, err := pgx.Connect(d.t.Context(), address.String())
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(d.t.Context())) })
	return conn
}

// ask runs a statement in which NAME is the name of the schema and its owner.
func (d *feedDatabase) ask(conn *pgx.Conn, statement string) ([][]string, error) {
	// The test's own context has ended when its schema is dropped.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.t.Context()), time.Minute)
	defer cancel()
	results, err := conn.PgConn().Exec(ctx, strings.ReplaceAll(statement, "NAME", d.schema)).ReadAll()
	if err != nil {
		return nil, err
	}
	var lines [][]string
	for _, result := range results {
		for _, row := range result.Rows {
			line := make([]string, len(row))
			for i, value := range row {
				line[i] = string(value)
				if value == nil {
					line[i] = "null"
				}
			}
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// run is ask of the server's user for a statement that has to succeed.
func (d *feedDatabase) run(statement string) {
	d.t.Helper()
	if _, err := d.ask(d.admin, statement); err != nil {
		d.t.Fatalf("%s: %v", statement, err)
	}
}

// answers wants a query to give these lines, their values parted by a bar.
func (d *feedDatabase) answers(t testing.TB, query string, want ...string) {
	t.Helper()
	d.answersTo(t, d.admin, query, want...)
}

func (d *feedDatabase) answersTo(t testing.TB, conn *pgx.Conn, query string, want ...string) {
	t.Helper()
	lines, err := d.ask(conn, query)
	if err != nil {
		t.Errorf("%s: %v", query, err)
		return
	}
	got := make([]string, len(lines))
	for i, line := range lines {
		got[i] = strings.Join(line, "|")
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s\ngives\n%s\nwant\n%s", query, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func (d *feedDatabase) Connection() *v1.WarehouseTableTarget {
	return &v1.WarehouseTableTarget{Account: &v1.Account{ProviderId: postgres.ID, SettingsVersion: postgres.SettingsVersion, Access: integrations.ByCredentials(d.credentials)}}
}

func (d *feedDatabase) Tables() []string {
	d.t.Helper()
	lines, err := d.ask(d.admin, "SELECT relname FROM pg_class WHERE relnamespace = 'NAME'::regnamespace AND relkind IN ('r', 'v', 'm') ORDER BY relname COLLATE \"C\"")
	if err != nil {
		d.t.Fatal(err)
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line[0]
	}
	return names
}

// Rows has the values as warehouse.Values names them.
func (d *feedDatabase) Rows(table string) []map[string]any {
	d.t.Helper()
	// A statement that was prepared would fail once a view has another column.
	rows, _ := d.admin.Query(d.t.Context(), "SELECT * FROM "+pgx.Identifier{d.schema, table}.Sanitize()+" ORDER BY id", pgx.QueryExecModeExec)
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (map[string]any, error) {
		out := make(map[string]any)
		for i, raw := range row.RawValues() {
			field := row.FieldDescriptions()[i]
			value, err := valueOf(field, raw)
			if err != nil {
				return nil, err
			}
			out[field.Name] = value
		}
		return out, nil
	})
	if server, ok := errors.AsType[*pgconn.PgError](err); ok && server.Code == "42P01" {
		return nil
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return found
}

func valueOf(field pgconn.FieldDescription, raw []byte) (any, error) {
	if raw == nil {
		return nil, nil //nolint:nilnil // An empty value.
	}
	types := pgtype.NewMap()
	switch field.DataTypeOID {
	case pgtype.Int8OID:
		return scanned[int64](types, field, raw)
	case pgtype.TextOID:
		return string(raw), nil
	case pgtype.BoolOID:
		return scanned[bool](types, field, raw)
	case pgtype.Float8OID:
		return scanned[float64](types, field, raw)
	case pgtype.TimestamptzOID, pgtype.DateOID:
		return scanned[time.Time](types, field, raw)
	case pgtype.NumericOID:
		return scanned[string](types, field, raw)
	case pgtype.Int8ArrayOID:
		return scanned[[]int64](types, field, raw)
	case pgtype.JSONBOID:
		text, err := scanned[string](types, field, raw)
		if err != nil || !strings.HasPrefix(text, "[") {
			return json.RawMessage(text), err
		}
		objects := []json.RawMessage{}
		return objects, json.Unmarshal([]byte(text), &objects)
	}
	return nil, fmt.Errorf("a value of the type %d", field.DataTypeOID)
}

func scanned[T any](types *pgtype.Map, field pgconn.FieldDescription, raw []byte) (T, error) {
	var value T
	err := types.Scan(field.DataTypeOID, field.Format, raw, &value)
	return value, err
}

func (d *feedDatabase) MakeTable(name string) {
	d.t.Helper()
	d.run(`CREATE TABLE NAME."` + name + `" (id bigint); INSERT INTO NAME."` + name + `" VALUES (7)`)
}

func (d *feedDatabase) MakeView(name, table string) {
	d.t.Helper()
	d.run(`CREATE VIEW NAME."` + name + `" AS SELECT id FROM NAME."` + table + `"`)
}

// Drop takes the view in front of the rows along, as PostgreSQL asks for.
func (d *feedDatabase) Drop(table string) {
	d.t.Helper()
	d.run(`DROP TABLE NAME."` + table + `__internal" CASCADE`)
}

// Hold locks the table against changes, as an index does that is being made.
func (d *feedDatabase) Hold(table string) (release func()) {
	d.t.Helper()
	conn := d.connect("")
	if _, err := d.ask(conn, `BEGIN; LOCK TABLE NAME."`+table+`__internal" IN SHARE MODE`); err != nil {
		d.t.Fatal(err)
	}
	return func() {
		if _, err := d.ask(conn, "ROLLBACK"); err != nil {
			d.t.Error(err)
		}
	}
}

func TestHoldsToTheContract(t *testing.T) {
	integrationstest.WarehouseSuite(t, postgres.New(true), func(t testing.TB) integrationstest.TestedDatabase { return newFeedDatabase(t) })
}

// eachFeed runs a test against the adapter embedded and over gRPC, each time with an empty schema.
func eachFeed(t *testing.T, run func(t *testing.T, executor integrations.Executor, db *feedDatabase)) {
	t.Helper()
	embedded := registry(t, true)
	for name, executor := range map[string]integrations.Executor{"embedded": embedded, "grpc": integrationstest.Remote(t, embedded)} {
		t.Run(name, func(t *testing.T) { run(t, executor, newFeedDatabase(t)) })
	}
}

// with is the credentials with some changed.
func (d *feedDatabase) with(changes map[string]string) map[string]string {
	changed := maps.Clone(d.credentials)
	maps.Copy(changed, changes)
	return changed
}
