package postgres_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/structpb"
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
			t.Fatal("POSTGRES_TEST_URL is not set")
		}
		t.Skip("POSTGRES_TEST_URL is not set")
	}
	address, err := url.Parse(raw)
	if err != nil {
		t.Fatal("POSTGRES_TEST_URL is not a URL")
	}
	conn, err := pgx.Connect(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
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
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+db.schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	db.exec(t, "CREATE SCHEMA "+db.schema)
	return db
}

func (d *database) exec(t *testing.T, statement string) {
	t.Helper()
	if _, err := d.conn.Exec(t.Context(), strings.ReplaceAll(statement, "SCHEMA.", d.schema+".")); err != nil {
		t.Fatal(err)
	}
}

func (d *database) request(table string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{
			ProviderId: postgres.ID, SettingsVersion: 1, Id: d.credentials["host"] + ":" + d.credentials["port"] + "/" + d.credentials["database"],
			Access: integrations.ByCredentials(d.credentials),
		},
		StreamId: "customers", SyncMode: "all",
		Parameters: map[string]string{"table": d.schema + "." + table},
	}
}

func registry(t *testing.T, allowPrivate bool) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(postgres.New(allowPrivate)); err != nil {
		t.Fatal(err)
	}
	return registry
}

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, allowPrivate bool, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	embedded := registry(t, allowPrivate)
	for name, executor := range map[string]integrations.Executor{"embedded": embedded, "grpc": integrationstest.Remote(t, embedded)} {
		t.Run(name, func(t *testing.T) { run(t, executor) })
	}
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// readAll follows the checkpoints to the end.
func readAll(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) (operations []*v1.ImportOperation, pages int) {
	t.Helper()
	for {
		page := read(t, executor, req)
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			t.Fatalf("page %d: %s", pages, page.GetIssue().GetKind())
		}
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

func check(t *testing.T, executor integrations.Executor, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: postgres.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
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
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		req := db.request("sync")
		req.Parameters["columns"] = "tier, seats,rate, active,joined,seen,note,key, "
		operations, _ := readAll(t, executor, req)
		if got := ids(operations); !slices.Equal(got, []string{"9", "10", "11", "100"}) {
			t.Fatalf("ids = %v", got)
		}
		ada := operations[0].GetCustomer()
		if ada.GetEmail() != "ada@example.com" || ada.GetPhone() != "+12025550147" || ada.GetFirstName() != "Ada" ||
			ada.GetLastName() != "Lovelace" || ada.GetLocale() != "en-GB" {
			t.Fatalf("person = %v", ada)
		}
		subscription := ada.GetEmailSubscription()
		if subscription.GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED ||
			!subscription.GetRecordedAt().AsTime().Equal(time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)) {
			t.Fatalf("subscription = %v", subscription)
		}
		want := map[string]any{
			"custom.tier": "team", "custom.seats": 5.0, "custom.rate": 12.5, "custom.active": true, "custom.joined": "2026-01-02",
			"custom.seen": "2026-01-02T03:04:05.000000Z", "custom.key": "6b8f0a52-6f3e-4b0c-9a55-0d7c4f2f3f11",
		}
		if got := (&structpb.Struct{Fields: ada.GetProperties()}).AsMap(); !maps.Equal(got, want) {
			t.Fatalf("properties = %v", got)
		}
		grace := operations[1].GetCustomer()
		if grace.GetEmailSubscription().GetState() != v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED ||
			grace.GetEmailSubscription().GetRecordedAt() != nil || len(grace.GetProperties()) != 1 {
			t.Fatalf("person = %v", grace)
		}
		if alan := operations[2].GetCustomer(); alan.GetEmailSubscription() != nil {
			t.Fatalf("person without an answer = %v", alan)
		}
		if operations[3].GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
			t.Fatalf("person with an unknown answer = %v", operations[3])
		}
		if strings.Contains(fmt.Sprint(operations), "secret-hash") {
			t.Fatal("a column nobody named was read")
		}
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
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		req := db.request("people")
		req.Parameters["columns"] = "account,seats,share,size"
		operations, _ := readAll(t, executor, req)
		if got := ids(operations); !slices.Equal(got, []string{"1", "2"}) {
			t.Fatalf("ids = %v", got)
		}
		want := map[string]any{"custom.seats": 9007199254740991.0, "custom.share": 0.1, "custom.size": 1e20}
		if got := (&structpb.Struct{Fields: operations[0].GetCustomer().GetProperties()}).AsMap(); !maps.Equal(got, want) {
			t.Errorf("properties = %v", got)
		}
		if operations[1].GetSkipped() == nil {
			t.Errorf("person with a long unknown answer = %v", operations[1])
		}
	})
}

func TestPagesInTheOrderOfTheID(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TABLE SCHEMA.numbered (id int PRIMARY KEY, email text, updated_at timestamptz)`)
	db.exec(t, `INSERT INTO SCHEMA.numbered SELECT n, n || '@example.com', now() FROM generate_series(1, 401) n`)
	db.exec(t, `CREATE TABLE SCHEMA."Camel" (id uuid PRIMARY KEY, email varchar(80), "updatedAt" timestamp)`)
	db.exec(t, `INSERT INTO SCHEMA."Camel" SELECT gen_random_uuid(), n || '@example.com', now() FROM generate_series(1, 400) n`)
	db.exec(t, `CREATE TABLE SCHEMA.wide (id text PRIMARY KEY, email text, updated_at timestamptz`+wide(", %s text")+`)`)
	db.exec(t, `INSERT INTO SCHEMA.wide SELECT 'it''s ' || n, n || '@example.com', now()`+wide(", repeat('x', 1000)")+` FROM generate_series(1, 100) n`)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		for name, want := range map[string]struct{ people, pages int }{"numbered": {401, 3}, "Camel": {400, 2}, "wide": {100, 2}} {
			req := db.request(name)
			if name == "wide" {
				req.Parameters["columns"] = strings.TrimPrefix(wide(",%s"), ",")
			}
			operations, pages := readAll(t, executor, req)
			unique := slices.Compact(slices.Sorted(slices.Values(ids(operations))))
			if len(operations) != want.people || len(unique) != want.people || pages != want.pages {
				t.Errorf("%s: %d people, %d of them different, in %d pages", name, len(operations), len(unique), pages)
			}
		}
	})
}

func wide(format string) string {
	var out strings.Builder
	for i := range 20 {
		if strings.Contains(format, "%s") {
			fmt.Fprintf(&out, format, fmt.Sprintf("c%d", i))
		} else {
			out.WriteString(format)
		}
	}
	return out.String()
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
			req := db.request(name)
			req.Window = &v1.ImportReadWindow{UpdatedFrom: "2026-01-01T12:00:00+02:00", UpdatedUntil: "2026-01-01T11:00:00Z"}
			operations, _ := readAll(t, executor, req)
			if got := ids(operations); !slices.Equal(got, []string{"2", "3"}) {
				t.Errorf("%s: ids = %v", name, got)
			}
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
		for _, table := range []string{"missing", "no_time", "no_address", "number_email", "float_id", "repeated", "same_number", "refreshed", "loose_id", "broken", `fine"; DROP TABLE fine; --`, ""} {
			if page := read(t, executor, db.request(table)); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("table %q: %s", table, page.GetIssue().GetKind())
			}
		}
		for _, columns := range []string{"missing", "document", `email", (SELECT 1)`} {
			req := db.request("fine")
			req.Parameters["columns"] = columns
			if page := read(t, executor, req); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("columns %q: %s", columns, page.GetIssue().GetKind())
			}
		}
		req := db.request("fine")
		req.Account.Id = "elsewhere.example.com:5432/shop"
		if page := read(t, executor, req); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("another account: %s", page.GetIssue().GetKind())
		}
	})
}

func TestNeverWrites(t *testing.T) {
	db := newDatabase(t)
	db.exec(t, `CREATE TABLE SCHEMA.log (at timestamptz)`)
	db.exec(t, `CREATE FUNCTION SCHEMA.write() RETURNS int LANGUAGE sql VOLATILE AS 'INSERT INTO `+db.schema+`.log VALUES (now()) RETURNING 1'`)
	db.exec(t, `CREATE VIEW SCHEMA.writing AS SELECT SCHEMA.write() AS id, 'a@example.com' AS email, now() AS updated_at`)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		if page := read(t, executor, db.request("writing")); page.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			t.Error("a view that writes was read")
		}
	})
	var rows int
	if err := db.conn.QueryRow(t.Context(), "SELECT count(*) FROM "+db.schema+".log").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows written, %v", rows, err)
	}
}

func TestChecksTheConnection(t *testing.T) {
	db := newDatabase(t)
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		report := check(t, executor, db.credentials)
		if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != db.request("").GetAccount().GetId() {
			t.Fatalf("report = %v", report)
		}
		wrong := maps.Clone(db.credentials)
		wrong["database"] = "no_such_database"
		if report := check(t, executor, wrong); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("a missing database = %v", report)
		}
	})
	each(t, false, func(t *testing.T, executor integrations.Executor) {
		guarded := maps.Clone(db.credentials)
		guarded["tls"] = "unverified"
		if report := check(t, executor, guarded); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("a private address = %v", report)
		}
	})
}
