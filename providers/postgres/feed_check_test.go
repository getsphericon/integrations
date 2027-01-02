package postgres_test

import (
	"bytes"
	"maps"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// feature is what a check says of a feed, which an issue keeps from being available.
func feature(issue *v1.Issue) *v1.FeatureCheck {
	availability := v1.CheckState_CHECK_STATE_AVAILABLE
	if issue != nil {
		availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: availability, Issue: issue}
}

func lacks(rights ...string) *v1.FeatureCheck {
	lacking := feature(denied())
	lacking.MissingRights = rights
	return lacking
}

// checksFeed wants a check to find the connection available and to say this of its feed.
func checksFeed(t *testing.T, executor integrations.Executor, credentials map[string]string, want *v1.FeatureCheck) {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), request(credentials, example))
	require.NoError(t, err)
	same(t, &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: accountID(credentials), Features: []*v1.FeatureCheck{want},
	}, response)
}

func TestSaysWhatAFeedLacks(t *testing.T) {
	// rewritten has the server asked something else, of the same length.
	rewritten := func(db *feedDatabase, asked, instead string) {
		instead += strings.Repeat(" ", len(asked)-len(instead))
		db.credentials = db.through(func(sent []byte) ([]byte, bool) { return bytes.ReplaceAll(sent, []byte(asked), []byte(instead)), true })
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, db *feedDatabase)
		want   *v1.FeatureCheck
	}{
		"nothing": {func(*testing.T, *feedDatabase) {}, feature(nil)},
		"nothing, in a schema with tables of others": {func(_ *testing.T, db *feedDatabase) { db.MakeTable("customers") }, feature(nil)},
		"nothing, with rights in the schema of somebody else": {func(_ *testing.T, db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE, CREATE ON SCHEMA NAME TO NAME")
		}, feature(nil)},
		"nothing, with a name in capitals": {func(t *testing.T, db *feedDatabase) {
			db.run(`CREATE SCHEMA "A ""b"" NAME" AUTHORIZATION NAME`)
			t.Cleanup(func() { db.run(`DROP SCHEMA "A ""b"" NAME" CASCADE`) })
			db.credentials["schema"] = `A "b" ` + db.schema
		}, feature(nil)},
		"the setting":      {func(_ *testing.T, db *feedDatabase) { delete(db.credentials, "schema") }, feature(setup("schema"))},
		"a name that fits": {func(_ *testing.T, db *feedDatabase) { db.credentials["schema"] = strings.Repeat("ω", 32) }, feature(setup("schema"))},
		"the schema":       {func(_ *testing.T, db *feedDatabase) { db.credentials["schema"] = "example_missing" }, feature(setup("schema"))},
		"the right to make a table": {func(_ *testing.T, db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE ON SCHEMA NAME TO NAME")
		}, lacks("CREATE ON SCHEMA")},
		"the right to look in": {func(_ *testing.T, db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT CREATE ON SCHEMA NAME TO NAME")
		}, lacks("USAGE ON SCHEMA")},
		"every right": {func(_ *testing.T, db *feedDatabase) { db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER") }, lacks("USAGE ON SCHEMA", "CREATE ON SCHEMA")},
		"tables of its own": {func(t *testing.T, db *feedDatabase) {
			send(t, registry(t, true), db.target("tags"), nil)
			db.run("ALTER TABLE NAME.tags__internal OWNER TO CURRENT_USER")
		}, lacks("OWNER")},
		"to be the owner, and not one of its members": {func(t *testing.T, db *feedDatabase) {
			send(t, registry(t, true), db.target("tags"), nil)
			db.run("CREATE ROLE next_NAME LOGIN PASSWORD " + db.literal(feedPassword) + "; GRANT NAME TO next_NAME")
			t.Cleanup(func() { db.run("DROP ROLE next_NAME") })
			db.credentials["username"] = "next_" + db.schema
		}, lacks("OWNER")},
		"a database that is not published whole": {func(t *testing.T, db *feedDatabase) {
			db.run("CREATE PUBLICATION all_NAME FOR ALL TABLES")
			t.Cleanup(func() { db.run("DROP PUBLICATION all_NAME") })
		}, feature(setup("database"))},
		"leave to write":         {func(_ *testing.T, db *feedDatabase) { db.run("ALTER ROLE NAME SET default_transaction_read_only = on") }, feature(setup(""))},
		"a server that is first": {func(_ *testing.T, db *feedDatabase) { rewritten(db, "pg_is_in_recovery()", "true") }, feature(setup("host"))},
		"a newer server":         {func(_ *testing.T, db *feedDatabase) { rewritten(db, "::int / 10000", "::int / 20000") }, feature(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED})},
		"a database of all characters": {func(t *testing.T, db *feedDatabase) {
			db.run("CREATE DATABASE latin_NAME ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0")
			t.Cleanup(func() { db.run("DROP DATABASE latin_NAME") })
			db.credentials["database"] = "latin_" + db.schema
		}, feature(setup("database"))},
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				c.change(t, db)
				before := db.Tables()
				checksFeed(t, executor, db.credentials, c.want)
				assert.Equal(t, before, db.Tables())
			})
		})
	}
}

// Somebody who only imports people names no schema and may read one view. Nothing else is asked of them.
func TestAsksNothingOfADataSourceAlone(t *testing.T) {
	eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
		db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE ON SCHEMA NAME TO NAME")
		db.run("CREATE VIEW NAME.contacts_sync AS SELECT 1 AS id, 'ann@example.com' AS email, now() AS updated_at; GRANT SELECT ON NAME.contacts_sync TO NAME")
		credentials := maps.Clone(db.credentials)
		delete(credentials, "schema")
		same(t, &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: accountID(credentials)}, check(t, executor, credentials))
		same(t, &v1.ReadImportPageResponse{
			Complete: true, Operations: []*v1.ImportOperation{person(&v1.Customer{ExternalId: "1", Email: "ann@example.com"})},
		}, read(t, executor, &v1.ReadImportPageRequest{
			Account: &v1.Account{
				ProviderId: postgres.ID, SettingsVersion: postgres.SettingsVersion, Id: accountID(credentials), Access: integrations.ByCredentials(credentials),
			},
			StreamId: "customers", SyncMode: "all", Parameters: map[string]string{"table": db.schema + ".contacts_sync"},
		}))
		// A load that comes all the same names the setting, and so does a load of a schema that went away.
		target := db.target("tags")
		for _, schema := range []string{"", "example_missing"} {
			target.Account.Access = integrations.ByCredentials(db.with(map[string]string{"schema": schema}))
			load, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
			require.NoError(t, err)
			same(t, &v1.LoadWarehouseTableResponse{Issue: setup("schema")}, load, "into the schema %q", schema)
		}
	})
}

// What would not let go of a table is told before its history is loaded in vain. The server itself says what that is:
// where the check refuses, a swap fails, and nowhere else.
func TestSaysWhatHoldsATable(t *testing.T) {
	for name, c := range map[string]struct {
		made string
		held bool
	}{
		"a view":                       {"CREATE VIEW reports_NAME.own AS SELECT name FROM NAME.tags__internal", true},
		"a view of no column":          {"CREATE VIEW NAME.own AS SELECT count(*) FROM NAME.tags__internal", true},
		"a materialized view":          {"CREATE MATERIALIZED VIEW reports_NAME.own AS SELECT * FROM NAME.tags__internal", true},
		"a foreign key":                {"CREATE TABLE reports_NAME.own (tag_id bigint REFERENCES NAME.tags__internal)", true},
		"a function's body":            {"CREATE FUNCTION reports_NAME.own() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT count(*) FROM NAME.tags__internal; END", true},
		"a function's answer":          {"CREATE FUNCTION reports_NAME.own() RETURNS SETOF NAME.tags__internal LANGUAGE sql AS 'SELECT * FROM NAME.tags__internal'", true},
		"a column of its rows":         {"CREATE TABLE reports_NAME.own (tag NAME.tags__internal)", true},
		"a table that inherits it":     {"CREATE TABLE reports_NAME.own () INHERITS (NAME.tags__internal)", true},
		"a policy of another table":    {"CREATE TABLE reports_NAME.own (id bigint); CREATE POLICY own ON reports_NAME.own USING (id IN (SELECT id FROM NAME.tags__internal))", true},
		"a foreign key to a new index": {"CREATE UNIQUE INDEX ON NAME.tags__internal (id, version); CREATE TABLE reports_NAME.own (a bigint, b bigint, FOREIGN KEY (a, b) REFERENCES NAME.tags__internal (id, version))", true},
		"a view beside its own":        {"CREATE VIEW reports_NAME.tags AS SELECT id FROM NAME.tags__internal", true},

		"nothing":                       {"SELECT 1", false},
		"a view of the feed's own view": {"CREATE VIEW reports_NAME.own AS SELECT * FROM NAME.tags; CREATE MATERIALIZED VIEW reports_NAME.kept AS SELECT * FROM NAME.tags", false},
		"an index and statistics":       {"CREATE INDEX ON NAME.tags__internal (name); CREATE STATISTICS NAME.own ON id, version FROM NAME.tags__internal", false},
		"a foreign key to itself":       {"ALTER TABLE NAME.tags__internal ADD FOREIGN KEY (version) REFERENCES NAME.tags__internal (id), ADD CHECK (id > 0)", false},
		"a default and its sequence":    {"CREATE SEQUENCE NAME.own; ALTER SEQUENCE NAME.own OWNER TO NAME; ALTER SEQUENCE NAME.own OWNED BY NAME.tags__internal.version; ALTER TABLE NAME.tags__internal ALTER version SET DEFAULT nextval('NAME.own')", false},
		"a trigger, a rule and a publication": {
			"CREATE TRIGGER own BEFORE UPDATE ON NAME.tags__internal FOR EACH ROW EXECUTE FUNCTION suppress_redundant_updates_trigger(); " +
				"CREATE RULE own AS ON INSERT TO NAME.tags__internal DO ALSO NOTHING; CREATE PUBLICATION own_NAME FOR TABLE NAME.tags__internal", false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				db.analyst()
				t.Cleanup(func() { db.run("DROP PUBLICATION IF EXISTS own_NAME; DROP SCHEMA reports_NAME CASCADE") })
				send(t, executor, db.target("tags"), nil)
				db.run(c.made)
				var want *v1.Issue
				if c.held {
					want = setup("")
				}
				checksFeed(t, executor, db.credentials, feature(want))
				response, err := executor.SwapWarehouseTable(t.Context(), db.beside(t, executor, "tags", "anew"))
				require.NoError(t, err)
				same(t, &v1.SwapWarehouseTableResponse{Issue: want}, response)
				// The guide has a customer find the same.
				lines, err := db.ask(db.admin, guide(t, db)[9])
				require.NoError(t, err)
				if c.held {
					assert.NotEmpty(t, lines)
				} else {
					assert.Empty(t, lines)
				}
			})
		})
	}
	// It would hold the table from the swap on, and until then keep another load from beginning.
	t.Run("a view of the table that is loaded anew", func(t *testing.T) {
		eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
			db.beside(t, executor, "tags", "anew")
			db.run("CREATE VIEW NAME.own AS SELECT id FROM NAME.tags__new")
			checksFeed(t, executor, db.credentials, feature(setup("")))
			db.answers(t, guide(t, db)[9], db.schema+".tags__new|view "+db.schema+".own")
		})
	})
}
