package clickhouse_test

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/clickhouse"
	"google.golang.org/protobuf/proto"
)

var quiet = log.New(io.Discard, "", 0)

func registry(t testing.TB, allowPrivate bool) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(clickhouse.New(allowPrivate)); err != nil {
		t.Fatal(err)
	}
	return registry
}

// each runs a test against the adapter embedded and over gRPC, each time with an empty database.
func each(t *testing.T, run func(t *testing.T, executor integrations.Executor, db *database)) {
	t.Helper()
	embedded := registry(t, true)
	for name, executor := range map[string]integrations.Executor{"embedded": embedded, "grpc": integrationstest.Remote(t, embedded)} {
		t.Run(name, func(t *testing.T) { run(t, executor, newDatabase(t)) })
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string, feed string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: clickhouse.ID, SettingsVersion: clickhouse.SettingsVersion, Access: integrations.ByCredentials(credentials)}, WarehouseFeed: feed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestReadsEveryVersionOfItsSettings(t *testing.T) {
	integrationstest.SettingsVersions(t, registry(t, false), clickhouse.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		credentials := maps.Clone(example.Account)
		// Nothing listens there, and the guard refuses it before a packet is sent.
		credentials["host"] = "127.0.0.1"
		if got := check(t, executor, credentials, "").GetIssue(); got.GetSetting() != "host" {
			t.Errorf("the check answers %v", got)
		}
	})
}

// through answers for the server of db, with a change to what is asked.
func (d *database) through(change func(statement string) (string, bool)) map[string]string {
	d.t.Helper()
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: d.server.Scheme, Host: d.server.Host})
	credentials := secured(d.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		statement, pass := change(string(body) + r.URL.Query().Get("query"))
		if !pass {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if statement != "" {
			body = []byte(statement)
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		proxy.ServeHTTP(w, r)
	}))
	for _, name := range []string{"database", "username", "password"} {
		credentials[name] = d.credentials[name]
	}
	return credentials
}

func TestSaysWhatIsWrongWithTheSettings(t *testing.T) {
	setup := func(setting string) *v1.Issue {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: setting}
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, db *database)
		public bool
		want   *v1.Issue
	}{
		"nothing": {},
		"an old server": {change: func(_ *testing.T, db *database) {
			db.credentials = db.through(func(statement string) (string, bool) {
				if strings.Contains(statement, "splitByChar") {
					return strings.ReplaceAll(statement, "version()", "'26.2.19.43'"), true
				}
				return "", true
			})
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}},
		// This is what 25.3 says.
		"a server too old for the settings": {change: func(t *testing.T, db *database) {
			db.credentials = secured(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-ClickHouse-Exception-Code", "115")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, "Code: 115. DB::Exception: Setting deduplicate_insert is neither a builtin setting nor started with the prefix 'SQL_'. (UNKNOWN_SETTING)")
			}))
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED, ErrorCode: 115}},
		"a wrong password": {change: func(_ *testing.T, db *database) {
			db.credentials["username"], db.credentials["password"] = db.user(), "example-wrong"
		},
			want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: 516}},
		"an unknown database": {change: func(_ *testing.T, db *database) { db.credentials["database"] = "example_missing" },
			want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, ErrorCode: 81, Setting: "database"}},
		"an unknown authority":      {change: func(_ *testing.T, db *database) { delete(db.credentials, "caCertificate") }, want: setup("caCertificate")},
		"an unreadable certificate": {change: func(_ *testing.T, db *database) { db.credentials["caCertificate"] = "example" }, want: setup("caCertificate")},
		"a certificate on one line": {change: func(_ *testing.T, db *database) {
			db.credentials["caCertificate"] = strings.ReplaceAll(db.credentials["caCertificate"], "\n", " ")
		}},
		// No authority the member can give makes these two valid.
		"an expired certificate": {change: func(t *testing.T, db *database) {
			db.credentials = secured(t, http.NotFoundHandler(), certificate(t, time.Now().Add(-2*time.Hour)))
		}, want: setup("")},
		"a certificate of the future": {change: func(t *testing.T, db *database) {
			db.credentials = secured(t, http.NotFoundHandler(), certificate(t, time.Now().Add(time.Hour)))
		}, want: setup("")},
		"a certificate of another host": {change: func(_ *testing.T, db *database) { db.credentials["host"] = "localhost" }, want: setup("host")},
		"a private address":             {public: true, want: setup("host")},
		"a name that does not exist":    {change: func(_ *testing.T, db *database) { db.credentials["host"] = "db.example.invalid" }, want: setup("host")},
		"a host with a path":            {change: func(_ *testing.T, db *database) { db.credentials["host"] = "https://db.example.com/" }, want: setup("host")},
		"the port of plain HTTP":        {change: func(_ *testing.T, db *database) { db.credentials["port"] = db.server.Port() }, want: setup("port")},
		"another service": {change: func(t *testing.T, db *database) { db.credentials = secured(t, http.NotFoundHandler()) },
			want: setup("host")},
		"a service that redirects": {change: func(t *testing.T, db *database) {
			db.credentials = secured(t, http.RedirectHandler("http://127.0.0.1:1/", http.StatusFound))
		}, want: setup("host")},
		"a gateway without a server": {change: func(_ *testing.T, db *database) {
			db.credentials = db.through(func(string) (string, bool) { return "", false })
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}},
		"a user who may only read": {change: func(_ *testing.T, db *database) {
			db.credentials["username"] = db.user("GRANT ALL ON "+db.name+".* TO NAME", "ALTER USER NAME SETTINGS readonly = 1")
			db.credentials["password"] = userPassword
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 164}},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			if c.change != nil {
				c.change(t, db)
			}
			embedded := registry(t, !c.public)
			for mode, executor := range map[string]integrations.Executor{"embedded": embedded, "grpc": integrationstest.Remote(t, embedded)} {
				response := check(t, executor, db.credentials, "example-feed")
				if !proto.Equal(response.GetIssue(), c.want) || (response.GetAccess() == v1.CheckState_CHECK_STATE_AVAILABLE) != (c.want == nil) {
					t.Errorf("%s: the check answers %v, want %v", mode, response, c.want)
				}
				target := db.Connection()
				target.Feed, target.Table = "example-feed", tableOf(t, "tags")
				load, err := executor.LoadWarehouseTable(t.Context(), target, nil, nil)
				// A load does not ask for the version.
				if name != "an old server" && (err != nil || !proto.Equal(load.GetIssue(), c.want)) {
					t.Errorf("%s: a load answers %v, %v, want %v", mode, load, err, c.want)
				}
			}
		})
	}
}

// A database that cannot exchange two tables is refused before anything is made in it.
func TestRefusesADatabaseOfAnotherEngine(t *testing.T) {
	each(t, func(t *testing.T, executor integrations.Executor, db *database) {
		name := db.name + "_memory"
		db.run("CREATE DATABASE " + name + " ENGINE = Memory")
		t.Cleanup(func() { db.run("DROP DATABASE " + name) })
		db.credentials["database"] = name
		want := &v1.FeatureCheck{
			Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE,
			Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: "database"},
		}
		if got := check(t, executor, db.credentials, "example-feed").GetFeatures(); len(got) != 1 || !proto.Equal(got[0], want) {
			t.Errorf("the check says %v, want %v", got, want)
		}
	})
}

// user makes a user who can do nothing but what the statements give, in which NAME is its name.
func (d *database) user(statements ...string) string {
	d.t.Helper()
	name := "user_" + d.name
	d.run("CREATE USER OR REPLACE " + name + " IDENTIFIED BY '" + userPassword + "'")
	d.t.Cleanup(func() { d.run("DROP USER IF EXISTS " + name) })
	for _, statement := range statements {
		d.run(strings.ReplaceAll(statement, "NAME", name))
	}
	return name
}

var everyRight = []string{
	"SELECT", "INSERT", "ALTER ADD COLUMN", "ALTER MODIFY COMMENT", "ALTER DELETE", "ALTER UPDATE", "CREATE TABLE", "CREATE VIEW", "DROP TABLE", "DROP VIEW",
}

func TestNamesTheRightThatIsMissing(t *testing.T) {
	missing := func(t *testing.T, executor integrations.Executor, db *database, rights ...string) {
		t.Helper()
		db.credentials["username"], db.credentials["password"] = "user_"+db.name, userPassword
		want := &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}
		if len(rights) != 0 {
			want.Availability, want.MissingRights = v1.CheckState_CHECK_STATE_UNAVAILABLE, rights
			want.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 497}
		}
		if got := check(t, executor, db.credentials, "example-feed").GetFeatures(); len(got) != 1 || !proto.Equal(got[0], want) {
			t.Errorf("the check says %v, want %v", got, want)
		}
		if left := db.Tables(); len(left) != 0 {
			t.Errorf("the check left %v", left)
		}
	}
	for _, right := range everyRight {
		t.Run(right, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				lacks := []string{right}
				if table, ok := strings.CutSuffix(right, "VIEW"); ok {
					// Who may do it to a table may do it to a view.
					lacks = []string{table + "TABLE", right}
				}
				user := db.user("GRANT "+strings.Join(everyRight, ", ")+" ON "+db.name+".* TO NAME", "REVOKE "+strings.Join(lacks, ", ")+" ON "+db.name+".* FROM NAME")
				if right == "ALTER UPDATE" {
					// Only an older server asks for it.
					db.MakeTable("deleted_from")
					_, err := db.ask(user, "DELETE FROM deleted_from WHERE id = 1")
					db.run("DROP TABLE deleted_from")
					if err == nil {
						missing(t, executor, db)
						return
					}
				}
				missing(t, executor, db, lacks...)
			})
		})
	}
	t.Run("several", func(t *testing.T) {
		each(t, func(t *testing.T, executor integrations.Executor, db *database) {
			db.user("GRANT SELECT, CREATE VIEW ON " + db.name + ".* TO NAME")
			missing(t, executor, db, "INSERT", "ALTER ADD COLUMN", "ALTER MODIFY COMMENT", "ALTER DELETE", "CREATE TABLE", "DROP TABLE", "DROP VIEW")
		})
	})
	// The server shows such a user no database at all.
	t.Run("all", func(t *testing.T) {
		each(t, func(t *testing.T, executor integrations.Executor, db *database) {
			db.user()
			missing(t, executor, db, "SELECT", "INSERT", "ALTER ADD COLUMN", "ALTER MODIFY COMMENT", "ALTER DELETE", "CREATE TABLE", "CREATE VIEW", "DROP TABLE", "DROP VIEW")
		})
	})
	// A server with table_engines_require_grant refuses the table, as this one does another statement.
	t.Run("of the engine", func(t *testing.T) {
		each(t, func(t *testing.T, executor integrations.Executor, db *database) {
			db.user("GRANT " + strings.Join(everyRight, ", ") + " ON " + db.name + ".* TO NAME")
			credentials := db.through(func(statement string) (string, bool) {
				if strings.HasPrefix(statement, "CREATE TABLE") {
					return "SELECT * FROM system.users", true
				}
				return "", true
			})
			maps.Copy(db.credentials, credentials)
			missing(t, executor, db, "TABLE ENGINE ON ReplacingMergeTree")
		})
	})
}

// A load is allowed far more time than a check, and a profile can allow the one and not the other.
func TestSaysThatALoadMayNotTakeItsTime(t *testing.T) {
	for _, limit := range []string{"max_execution_time = 60 MAX 60", "lock_acquire_timeout = 10 MAX 60"} {
		t.Run(limit, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				db.credentials["username"] = db.user("GRANT "+strings.Join(everyRight, ", ")+" ON "+db.name+".* TO NAME", "ALTER USER NAME SETTINGS "+limit)
				db.credentials["password"] = userPassword
				want := &v1.FeatureCheck{
					Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: v1.CheckState_CHECK_STATE_UNAVAILABLE,
					Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 452},
				}
				if got := check(t, executor, db.credentials, example).GetFeatures(); len(got) != 1 || !proto.Equal(got[0], want) {
					t.Errorf("the check says %v, want %v", got, want)
				}
			})
		})
	}
}

// A check that breaks off drops what it had made.
func TestLeavesNothingAfterACheckThatFailed(t *testing.T) {
	for _, step := range []string{"ADD COLUMN", "INSERT INTO", "SELECT DISTINCT", "DELETE FROM", "CREATE VIEW", "REPLACE VIEW", "EXCHANGE", "RENAME"} {
		t.Run(step, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				credentials := db.through(func(statement string) (string, bool) { return "", !strings.Contains(statement, step) })
				got := check(t, executor, credentials, "example-feed").GetFeatures()
				if len(got) != 1 || got[0].GetAvailability() != v1.CheckState_CHECK_STATE_UNKNOWN || got[0].GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
					t.Errorf("the check says %v", got)
				}
				if left := db.Tables(); len(left) != 0 {
					t.Errorf("the check left %v", left)
				}
			})
		})
	}
}

// The library reads the proxies once in a process, so the test runs itself again with one that does not exist.
func TestUsesNoProxyOfTheEnvironment(t *testing.T) {
	const again = "CLICKHOUSE_TEST_ADDRESS"
	if address := os.Getenv(again); address != "" {
		host, port, _ := net.SplitHostPort(address)
		credentials := map[string]string{"host": host, "port": port, "database": "feed", "username": "feed", "password": "example-password"}
		// The certificate is refused, so it was the server that answered.
		if got := check(t, registry(t, true), credentials, "").GetIssue().GetSetting(); got != "caCertificate" && got != "host" {
			t.Errorf("the server was not reached: %q", got)
		}
		return
	}
	// A proxy is never used for a loopback address.
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var own string
	for _, address := range addresses {
		if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil && network.IP.IsGlobalUnicast() {
			own = cmp.Or(own, network.IP.String())
		}
	}
	if own == "" {
		t.Skip("the machine has no address but the loopback one")
	}
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", net.JoinHostPort(own, "0"))
	if err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{}, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			reached <- struct{}{}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	//nolint:gosec // The test's own binary.
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsesNoProxyOfTheEnvironment$")
	command.Env = append(os.Environ(), again+"="+listener.Addr().String(), "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	_, _ = command.CombinedOutput()
	select {
	case <-reached:
	default:
		t.Error("the connection went another way than to the server")
	}
}
