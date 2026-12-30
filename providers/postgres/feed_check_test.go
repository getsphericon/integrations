package postgres_test

import (
	"bytes"
	"maps"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/postgres"
	"google.golang.org/protobuf/proto"
)

// checkFeed is what the check of a Connection says of its feed. The Connection itself has to be available.
func checkFeed(t testing.TB, executor integrations.Executor, credentials map[string]string) *v1.FeatureCheck {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: postgres.ID, SettingsVersion: postgres.SettingsVersion, Access: integrations.ByCredentials(credentials)}, WarehouseFeed: example,
	})
	if err != nil || response.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || response.GetIssue() != nil || len(response.GetFeatures()) != 1 {
		t.Fatalf("the check answers %v, %v", response, err)
	}
	return response.GetFeatures()[0]
}

func TestSaysWhatAFeedLacks(t *testing.T) {
	issue := func(kind v1.IssueKind, setting string) *v1.FeatureCheck {
		return &v1.FeatureCheck{Issue: &v1.Issue{Kind: kind, Setting: setting}}
	}
	setup := func(setting string) *v1.FeatureCheck { return issue(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, setting) }
	lacks := func(rights ...string) *v1.FeatureCheck {
		feature := issue(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, "")
		feature.MissingRights = rights
		return feature
	}
	// rewritten has the server asked something else, of the same length.
	rewritten := func(db *feedDatabase, asked, instead string) {
		instead += strings.Repeat(" ", len(asked)-len(instead))
		db.credentials = db.through(func(sent []byte) ([]byte, bool) { return bytes.ReplaceAll(sent, []byte(asked), []byte(instead)), true })
	}
	for name, c := range map[string]struct {
		change func(db *feedDatabase)
		want   *v1.FeatureCheck
	}{
		"nothing": {func(*feedDatabase) {}, &v1.FeatureCheck{}},
		"nothing, in a schema with tables of others": {func(db *feedDatabase) { db.MakeTable("customers") }, &v1.FeatureCheck{}},
		"nothing, with rights in the schema of somebody else": {func(db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE, CREATE ON SCHEMA NAME TO NAME")
		}, &v1.FeatureCheck{}},
		"nothing, with a name in capitals": {func(db *feedDatabase) {
			db.run(`CREATE SCHEMA "A ""b"" NAME" AUTHORIZATION NAME`)
			db.t.Cleanup(func() { db.run(`DROP SCHEMA "A ""b"" NAME" CASCADE`) })
			db.credentials["schema"] = `A "b" ` + db.schema
		}, &v1.FeatureCheck{}},
		"the setting":      {func(db *feedDatabase) { delete(db.credentials, "schema") }, setup("schema")},
		"a name that fits": {func(db *feedDatabase) { db.credentials["schema"] = strings.Repeat("ω", 32) }, setup("schema")},
		"the schema":       {func(db *feedDatabase) { db.credentials["schema"] = "example_missing" }, setup("schema")},
		"the right to make a table": {func(db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT USAGE ON SCHEMA NAME TO NAME")
		}, lacks("CREATE ON SCHEMA")},
		"the right to look in": {func(db *feedDatabase) {
			db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER; GRANT CREATE ON SCHEMA NAME TO NAME")
		}, lacks("USAGE ON SCHEMA")},
		"every right": {func(db *feedDatabase) { db.run("ALTER SCHEMA NAME OWNER TO CURRENT_USER") }, lacks("USAGE ON SCHEMA", "CREATE ON SCHEMA")},
		"tables of its own": {func(db *feedDatabase) {
			send(db.t, registry(db.t.(*testing.T), true), db.target("tags"), nil)
			db.run("ALTER TABLE NAME.tags__internal OWNER TO CURRENT_USER")
		}, lacks("OWNER")},
		"to be the owner, and not one of its members": {func(db *feedDatabase) {
			send(db.t, registry(db.t.(*testing.T), true), db.target("tags"), nil)
			db.run("CREATE ROLE next_NAME LOGIN PASSWORD '" + feedPassword + "'; GRANT NAME TO next_NAME")
			db.t.Cleanup(func() { db.run("DROP ROLE next_NAME") })
			db.credentials["username"] = "next_" + db.schema
		}, lacks("OWNER")},
		"a database that is not published whole": {func(db *feedDatabase) {
			db.run("CREATE PUBLICATION all_NAME FOR ALL TABLES")
			db.t.Cleanup(func() { db.run("DROP PUBLICATION all_NAME") })
		}, setup("database")},
		"leave to write":         {func(db *feedDatabase) { db.run("ALTER ROLE NAME SET default_transaction_read_only = on") }, setup("")},
		"a server that is first": {func(db *feedDatabase) { rewritten(db, "pg_is_in_recovery()", "true") }, setup("host")},
		"a newer server":         {func(db *feedDatabase) { rewritten(db, "::int / 10000", "::int / 20000") }, issue(v1.IssueKind_ISSUE_KIND_UNSUPPORTED, "")},
		"a database of all characters": {func(db *feedDatabase) {
			db.run("CREATE DATABASE latin_NAME ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0")
			db.t.Cleanup(func() { db.run("DROP DATABASE latin_NAME") })
			db.credentials["database"] = "latin_" + db.schema
		}, setup("database")},
	} {
		t.Run(name, func(t *testing.T) {
			eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
				c.change(db)
				before := db.Tables()
				want := proto.CloneOf(c.want)
				want.Capability, want.Availability = v1.Capability_CAPABILITY_WAREHOUSE_FEED, v1.CheckState_CHECK_STATE_AVAILABLE
				if want.GetIssue() != nil {
					want.Availability = v1.CheckState_CHECK_STATE_UNAVAILABLE
				}
				if got := checkFeed(t, executor, db.credentials); !proto.Equal(got, want) {
					t.Errorf("the check says %v, want %v", got, want)
				}
				if got := db.Tables(); len(got) != len(before) {
					t.Errorf("the check left %v, want %v", got, before)
				}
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
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: &v1.Account{ProviderId: postgres.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}})
		want := &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: credentials["host"] + ":" + credentials["port"] + "/" + credentials["database"],
		}
		if err != nil || !proto.Equal(response, want) {
			t.Errorf("the check answers %v, %v, want %v", response, err, want)
		}
		page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: postgres.ID, SettingsVersion: 1, Id: want.GetAccountId(), Access: integrations.ByCredentials(credentials)}, StreamId: "customers", SyncMode: "all",
			Parameters: map[string]string{"table": db.schema + ".contacts_sync"},
		})
		if err != nil || page.GetIssue() != nil || len(page.GetOperations()) != 1 {
			t.Errorf("an import answers %v, %v", page, err)
		}
		// A load that comes all the same names the setting, and so does a load of a schema that went away.
		target := db.target("tags")
		for _, schema := range []string{"", "example_missing"} {
			target.Account.Access = integrations.ByCredentials(db.with(map[string]string{"schema": schema}))
			load, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
			if err != nil || load.GetIssue().GetSetting() != "schema" {
				t.Errorf("a load into the schema %q answers %v, %v", schema, load, err)
			}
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
				want := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
				if c.held {
					want.Availability, want.Issue = v1.CheckState_CHECK_STATE_UNAVAILABLE, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
				}
				if got := checkFeed(t, executor, db.credentials); !proto.Equal(got, want) {
					t.Errorf("the check says %v, want %v", got, want)
				}
				response, err := executor.SwapWarehouseTable(t.Context(), db.beside(t, executor, "tags", "anew"))
				if err != nil || !proto.Equal(response.GetIssue(), want.GetIssue()) {
					t.Errorf("a swap answers %v, %v, want %v", response, err, want.GetIssue())
				}
				// The guide has a customer find the same.
				lines, err := db.ask(db.admin, guide(t, db)[8])
				if err != nil || (len(lines) != 0) != c.held {
					t.Errorf("the guide finds %v, %v", lines, err)
				}
			})
		})
	}
	// It would hold the table from the swap on, and until then keep another load from beginning.
	t.Run("a view of the table that is loaded anew", func(t *testing.T) {
		eachFeed(t, func(t *testing.T, executor integrations.Executor, db *feedDatabase) {
			db.beside(t, executor, "tags", "anew")
			db.run("CREATE VIEW NAME.own AS SELECT id FROM NAME.tags__new")
			if got := checkFeed(t, executor, db.credentials); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Errorf("the check says %v", got)
			}
			db.answers(t, guide(t, db)[8], db.schema+".tags__new|view "+db.schema+".own")
		})
	})
}
