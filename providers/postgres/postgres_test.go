package postgres_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// database is a schema of a real server that the test fills, and the settings that reach it.
type database struct {
	schema      string
	credentials map[string]string
	conn        *pgx.Conn
}

// newDatabase makes a schema on the server of POSTGRES_TEST_URL and drops it with the test. CI always
// has a server.
func newDatabase(t *testing.T) *database {
	t.Helper()
	raw := os.Getenv("POSTGRES_TEST_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			require.FailNow(t, "POSTGRES_TEST_URL is not set")
		}
		t.Skip("POSTGRES_TEST_URL is not set")
	}
	address, err := url.Parse(raw)
	if err != nil {
		// The error would show the password.
		require.FailNow(t, "POSTGRES_TEST_URL is not a URL")
	}
	conn, err := pgx.Connect(t.Context(), raw)
	require.NoError(t, err)
	password, _ := address.User.Password()
	if password == "" {
		password = "unused"
	}
	db := &database{schema: "people_" + strings.ToLower(rand.Text()), conn: conn, credentials: map[string]string{
		"host": address.Hostname(), "port": address.Port(), "database": strings.TrimPrefix(address.Path, "/"),
		"username": address.User.Username(), "password": password, "tls": "disable",
	}}
	t.Cleanup(func() {
		// The test's context has ended by now.
		ctx := context.WithoutCancel(t.Context())
		defer func() { _ = conn.Close(ctx) }()
		_, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{db.schema}.Sanitize()+" CASCADE")
		assert.NoError(t, err)
	})
	db.exec(t, "CREATE SCHEMA "+pgx.Identifier{db.schema}.Sanitize())
	return db
}

func (d *database) exec(t *testing.T, statement string) {
	t.Helper()
	_, err := d.conn.Exec(t.Context(), strings.ReplaceAll(statement, "SCHEMA.", d.schema+"."))
	require.NoError(t, err, statement)
}

func accountID(credentials map[string]string) string {
	return net.JoinHostPort(credentials["host"], credentials["port"]) + "/" + credentials["database"]
}

func (d *database) request(table string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{
			ProviderId: postgres.ID, SettingsVersion: 1, Id: accountID(d.credentials),
			Access: integrations.ByCredentials(d.credentials),
		},
		StreamId: "customers", SyncMode: "all",
		Parameters: map[string]string{"table": d.schema + "." + table},
	}
}

func registry(t *testing.T, allowPrivate bool) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(postgres.New(allowPrivate)))
	return registry
}

// modes are the adapter embedded and over gRPC.
func modes(t *testing.T, registry *executor.Registry) map[string]integrations.Executor {
	t.Helper()
	return map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)}
}

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, allowPrivate bool, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	for mode, executor := range modes(t, registry(t, allowPrivate)) {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

// same wants a message to be another one.
func same(t testing.TB, want, got proto.Message, about ...any) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()), about...)
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), req)
	require.NoError(t, err)
	return page
}

// readAll follows the checkpoints to the end.
func readAll(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) (operations []*v1.ImportOperation, pages int) {
	t.Helper()
	for {
		page := read(t, executor, req)
		require.Nil(t, page.GetIssue(), "page %d", pages)
		operations = append(operations, page.GetOperations()...)
		if pages++; page.GetComplete() {
			return operations, pages
		}
		req.Checkpoint = page.GetCheckpoint()
	}
}

func ids(operations []*v1.ImportOperation) []string {
	out := make([]string, len(operations))
	for i, operation := range operations {
		out[i] = operation.GetCustomer().GetExternalId() + operation.GetSkipped().GetExternalId()
	}
	return out
}

func request(credentials map[string]string, feed string) *v1.CheckConnectionRequest {
	return &v1.CheckConnectionRequest{
		Account:       &v1.Account{ProviderId: postgres.ID, SettingsVersion: postgres.SettingsVersion, Access: integrations.ByCredentials(credentials)},
		WarehouseFeed: feed,
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), request(credentials, ""))
	require.NoError(t, err)
	return report
}

func setup(setting string) *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: setting}
}

func unavailable() *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}

func denied() *v1.Issue { return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED} }

func refusedLogin() *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
}

// refuses wants a check to end with the issue and to say nothing else, the server's own words included.
func refuses(t *testing.T, executor integrations.Executor, credentials map[string]string, want *v1.Issue) {
	t.Helper()
	access := v1.CheckState_CHECK_STATE_UNAVAILABLE
	if want.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		access = v1.CheckState_CHECK_STATE_UNKNOWN
	}
	same(t, &v1.CheckConnectionResponse{Access: access, Issue: want}, check(t, executor, credentials))
}

func person(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

// skipped is a person whose answer about email could not be read.
func skipped(id string) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
		ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
	}}}
}

func properties(t *testing.T, values map[string]any) map[string]*structpb.Value {
	t.Helper()
	held, err := structpb.NewStruct(values)
	require.NoError(t, err)
	return held.GetFields()
}

func TestImportsPeopleOfAView(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TYPE SCHEMA.tier AS ENUM ('free', 'team')`)
	db.exec(t, `CREATE TABLE SCHEMA.users (id bigint PRIMARY KEY, email text, phone text, first_name text, last_name text, locale text,
		email_subscription text, email_subscription_at timestamptz, updated_at timestamptz NOT NULL,
		password_hash text, tier SCHEMA.tier, seats int, rate numeric(6,2), active boolean, joined date, seen timestamp, note text, key uuid)`)
	db.exec(t, `INSERT INTO SCHEMA.users VALUES
		(9, 'ada@example.com', '+1 (202) 555-0147', 'Ada', 'Lovelace', 'en-GB', 'subscribed', '2026-03-01T12:00:00+02', now(),
			'secret-hash', 'team', 5, 12.50, true, '2026-01-02', '2026-01-02 03:04:05', repeat('x', 1001), '6b8f0a52-6f3e-4b0c-9a55-0d7c4f2f3f11'),
		(10, 'grace@example.com', NULL, NULL, NULL, NULL, 'Unsubscribed', NULL, now(), 'secret-hash', NULL, NULL, 'NaN', false, NULL, NULL, '', NULL),
		(11, 'alan@example.com', NULL, NULL, NULL, NULL, NULL, NULL, now(), NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL),
		(100, 'joan@example.com', NULL, NULL, NULL, NULL, 'maybe', NULL, now(), NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)
	db.exec(t, `CREATE VIEW SCHEMA.sync AS SELECT * FROM SCHEMA.users`)
	// Nothing is here of a column that nobody named, which the password_hash is, nor of a text that is too long.
	want := []*v1.ImportOperation{
		person(&v1.Customer{
			ExternalId: "9", Email: "ada@example.com", Phone: "+12025550147", FirstName: "Ada", LastName: "Lovelace", Locale: "en-GB",
			EmailSubscription: &v1.EmailSubscription{
				State:      v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED,
				RecordedAt: timestamppb.New(time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)),
			},
			Properties: properties(t, map[string]any{
				"custom.tier": "team", "custom.seats": 5, "custom.rate": 12.5, "custom.active": true, "custom.joined": "2026-01-02",
				"custom.seen": "2026-01-02T03:04:05.000000Z", "custom.key": "6b8f0a52-6f3e-4b0c-9a55-0d7c4f2f3f11",
			}),
		}),
		person(&v1.Customer{
			ExternalId: "10", Email: "grace@example.com",
			EmailSubscription: &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED},
			Properties:        properties(t, map[string]any{"custom.active": false}),
		}),
		person(&v1.Customer{ExternalId: "11", Email: "alan@example.com"}),
		skipped("100"),
	}
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		req := db.request("sync")
		req.Parameters["columns"] = "tier, seats,rate, active,joined,seen,note,key, "
		operations, _ := readAll(t, executor, req)
		assert.Empty(t, cmp.Diff(want, operations, protocmp.Transform()))
	})
}

func TestReadsValuesAsTheyAre(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE DOMAIN SCHEMA.key AS bigint`)
	db.exec(t, `CREATE DOMAIN SCHEMA.person_key AS SCHEMA.key CHECK (VALUE > 0)`)
	db.exec(t, `CREATE TABLE SCHEMA.people (id SCHEMA.person_key, email text, email_subscription text, updated_at timestamptz,
		account bigint, seats bigint, share numeric, size float8)`)
	db.exec(t, `INSERT INTO SCHEMA.people VALUES
		(1, 'a@example.com', NULL, now(), 9007199254740993, 9007199254740991, 0.1, 1e20),
		(2, 'b@example.com', repeat('no ', 500), now(), NULL, NULL, NULL, NULL)`)
	want := []*v1.ImportOperation{
		// A double cannot hold the account.
		person(&v1.Customer{ExternalId: "1", Email: "a@example.com", Properties: properties(t, map[string]any{
			"custom.seats": 9007199254740991, "custom.share": 0.1, "custom.size": 1e20,
		})}),
		// The answer is long and unknown.
		skipped("2"),
	}
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		req := db.request("people")
		req.Parameters["columns"] = "account,seats,share,size"
		operations, _ := readAll(t, executor, req)
		assert.Empty(t, cmp.Diff(want, operations, protocmp.Transform()))
	})
}

func TestPagesInTheOrderOfTheID(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TABLE SCHEMA.numbered (id int PRIMARY KEY, email text, updated_at timestamptz)`)
	db.exec(t, `INSERT INTO SCHEMA.numbered SELECT n, n || '@example.com', now() FROM generate_series(1, 401) n`)
	db.exec(t, `CREATE TABLE SCHEMA."Camel" (id uuid PRIMARY KEY, email varchar(80), "updatedAt" timestamp)`)
	db.exec(t, `INSERT INTO SCHEMA."Camel" SELECT gen_random_uuid(), n || '@example.com', now() FROM generate_series(1, 400) n`)
	columns := make([]string, 20)
	for i := range columns {
		columns[i] = fmt.Sprintf("c%d", i)
	}
	db.exec(t, `CREATE TABLE SCHEMA.wide (id text PRIMARY KEY, email text, updated_at timestamptz, `+strings.Join(columns, " text, ")+` text)`)
	db.exec(t, `INSERT INTO SCHEMA.wide SELECT 'it''s ' || n, n || '@example.com', now()`+strings.Repeat(", repeat('x', 1000)", len(columns))+
		` FROM generate_series(1, 100) n`)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		t.Run("numbers", func(t *testing.T) {
			operations, pages := readAll(t, executor, db.request("numbered"))
			want := make([]string, 401)
			for i := range want {
				want[i] = strconv.Itoa(i + 1)
			}
			assert.Equal(t, want, ids(operations))
			assert.Equal(t, 3, pages)
		})
		t.Run("full pages", func(t *testing.T) {
			operations, pages := readAll(t, executor, db.request("Camel"))
			read := ids(operations)
			assert.Len(t, read, 400)
			assert.IsIncreasing(t, read)
			assert.Equal(t, 2, pages)
		})
		t.Run("rows of many bytes", func(t *testing.T) {
			req := db.request("wide")
			req.Parameters["columns"] = strings.Join(columns, ",")
			operations, pages := readAll(t, executor, req)
			want := make([]string, 100)
			for i := range want {
				want[i] = fmt.Sprintf("it's %d", i+1)
			}
			// The order of texts is that of the database.
			assert.ElementsMatch(t, want, ids(operations))
			assert.Equal(t, 2, pages)
		})
	})
}

func TestReadsThePeopleChangedInAPeriod(t *testing.T) {
	db := newDatabase(t)
	for name, kind := range map[string]string{"zoned": "timestamptz", "plain": "timestamp"} {
		db.exec(t, `CREATE TABLE SCHEMA.`+name+` (id int PRIMARY KEY, email text, updated_at `+kind+`)`)
		db.exec(t, `SET TimeZone = 'UTC'`)
		db.exec(t, `INSERT INTO SCHEMA.`+name+` VALUES (1, 'a@example.com', '2026-01-01 09:59:59.999999'), (2, 'b@example.com', '2026-01-01 10:00:00'),
			(3, 'c@example.com', '2026-01-01 10:59:59.999999'), (4, 'd@example.com', '2026-01-01 11:00:00'), (5, 'e@example.com', NULL)`)
	}
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		for _, name := range []string{"zoned", "plain"} {
			t.Run(name, func(t *testing.T) {
				req := db.request(name)
				req.Window = &v1.ImportReadWindow{UpdatedFrom: "2026-01-01T12:00:00+02:00", UpdatedUntil: "2026-01-01T11:00:00Z"}
				operations, _ := readAll(t, executor, req)
				assert.Equal(t, []string{"2", "3"}, ids(operations))
			})
		}
	})
}

func TestSaysWhatIsWrongWithTheTable(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TABLE SCHEMA.no_time (id int, email text)`)
	db.exec(t, `CREATE TABLE SCHEMA.no_address (id int, updated_at timestamptz)`)
	db.exec(t, `CREATE TABLE SCHEMA.number_email (id int, email int, updated_at timestamptz)`)
	db.exec(t, `CREATE TABLE SCHEMA.float_id (id float8, email text, updated_at timestamptz)`)
	db.exec(t, `CREATE TABLE SCHEMA.repeated (id int, email text, updated_at timestamptz)`)
	db.exec(t, `INSERT INTO SCHEMA.repeated VALUES (1, 'a@example.com'), (1, 'b@example.com')`)
	db.exec(t, `CREATE TABLE SCHEMA.fine (id int, email text, updated_at timestamptz, document jsonb)`)
	db.exec(t, `CREATE TABLE SCHEMA.same_number (id numeric, email text, updated_at timestamptz)`)
	db.exec(t, `INSERT INTO SCHEMA.same_number VALUES (1.0, 'a@example.com'), (1.00, 'b@example.com')`)
	db.exec(t, `CREATE MATERIALIZED VIEW SCHEMA.refreshed AS SELECT * FROM SCHEMA.fine`)
	// A text of an extension, as citext is.
	db.exec(t, `CREATE TYPE SCHEMA.loose`)
	db.exec(t, `CREATE FUNCTION SCHEMA.loose_in(cstring) RETURNS SCHEMA.loose LANGUAGE internal IMMUTABLE STRICT AS 'textin'`)
	db.exec(t, `CREATE FUNCTION SCHEMA.loose_out(SCHEMA.loose) RETURNS cstring LANGUAGE internal IMMUTABLE STRICT AS 'textout'`)
	db.exec(t, `CREATE TYPE SCHEMA.loose (INPUT = SCHEMA.loose_in, OUTPUT = SCHEMA.loose_out, LIKE = text, CATEGORY = 'S')`)
	db.exec(t, `CREATE TABLE SCHEMA.loose_id (id SCHEMA.loose, email text, updated_at timestamptz)`)
	db.exec(t, `CREATE VIEW SCHEMA.broken AS SELECT 1 / 0 AS id, 'a@example.com' AS email, now() AS updated_at`)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		refused := &v1.ReadImportPageResponse{Issue: setup("")}
		for _, table := range []string{"missing", "no_time", "no_address", "number_email", "float_id", "repeated", "same_number", "refreshed", "loose_id", "broken", `fine"; DROP TABLE fine; --`, ""} {
			t.Run("the table "+table, func(t *testing.T) { same(t, refused, read(t, executor, db.request(table))) })
		}
		for _, columns := range []string{"missing", "document", `email", (SELECT 1)`} {
			t.Run("the columns "+columns, func(t *testing.T) {
				req := db.request("fine")
				req.Parameters["columns"] = columns
				same(t, refused, read(t, executor, req))
			})
		}
		t.Run("another account", func(t *testing.T) {
			req := db.request("fine")
			req.Account.Id = "elsewhere.example.com:5432/shop"
			same(t, &v1.ReadImportPageResponse{Issue: refusedLogin()}, read(t, executor, req))
		})
		t.Run("nothing", func(t *testing.T) {
			same(t, &v1.ReadImportPageResponse{Complete: true}, read(t, executor, db.request("fine")))
		})
	})
}

func TestNeverWrites(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TABLE SCHEMA.log (at timestamptz)`)
	db.exec(t, `CREATE FUNCTION SCHEMA.write() RETURNS int LANGUAGE sql VOLATILE AS 'INSERT INTO SCHEMA.log VALUES (now()) RETURNING 1'`)
	db.exec(t, `CREATE VIEW SCHEMA.writing AS SELECT SCHEMA.write() AS id, 'a@example.com' AS email, now() AS updated_at`)
	written := func() (rows int) {
		t.Helper()
		require.NoError(t, db.conn.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{db.schema, "log"}.Sanitize()).Scan(&rows))
		return rows
	}
	// Whoever may write does so with this view.
	db.exec(t, `SELECT * FROM SCHEMA.writing`)
	before := written()
	require.Positive(t, before)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		same(t, &v1.ReadImportPageResponse{Issue: unavailable()}, read(t, executor, db.request("writing")))
	})
	assert.Equal(t, before, written())
}

func TestChecksTheConnection(t *testing.T) {
	db := newDatabase(t)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		same(t, &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: accountID(db.credentials)}, check(t, executor, db.credentials))
		wrong := maps.Clone(db.credentials)
		wrong["database"] = "no_such_database"
		refuses(t, executor, wrong, setup("database"))
	})
	t.Run("at a private address", func(t *testing.T) {
		each(t, false, func(t *testing.T, executor integrations.Executor) {
			guarded := maps.Clone(db.credentials)
			guarded["tls"] = "unverified"
			refuses(t, executor, guarded, setup("host"))
		})
	})
}
