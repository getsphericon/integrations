package clickhouse_test

import (
	"bytes"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/clickhouse"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

var quiet = log.New(io.Discard, "", 0)

func registry(t testing.TB, allowPrivate bool) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(clickhouse.New(allowPrivate)))
	return registry
}

// modes are the adapter embedded and over gRPC.
func modes(t *testing.T, registry *executor.Registry) map[string]integrations.Executor {
	t.Helper()
	return map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)}
}

// each runs a test against the adapter embedded and over gRPC, each time with an empty database.
func each(t *testing.T, run func(t *testing.T, executor integrations.Executor, db *database)) {
	t.Helper()
	for mode, executor := range modes(t, registry(t, true)) {
		t.Run(mode, func(t *testing.T) { run(t, executor, newDatabase(t)) })
	}
}

// same wants a message to be another one.
func same(t testing.TB, want, got proto.Message, about ...any) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()), about...)
}

func request(credentials map[string]string, feed string) *v1.CheckConnectionRequest {
	return &v1.CheckConnectionRequest{
		Account:       &v1.Account{ProviderId: clickhouse.ID, SettingsVersion: clickhouse.SettingsVersion, Access: integrations.ByCredentials(credentials)},
		WarehouseFeed: feed,
	}
}

func check(t *testing.T, executor integrations.Executor, credentials map[string]string, feed string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), request(credentials, feed))
	require.NoError(t, err)
	return response
}

func setup(setting string) *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: setting}
}

// denied is the server's own refusal of a right.
func denied() *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 497}
}

// state is what a check says of a thing with this issue.
func state(issue *v1.Issue) v1.CheckState {
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_UNSPECIFIED:
		return v1.CheckState_CHECK_STATE_AVAILABLE
	case v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_THROTTLED:
		return v1.CheckState_CHECK_STATE_UNKNOWN
	default:
		return v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
}

func feature(issue *v1.Issue) *v1.FeatureCheck {
	return &v1.FeatureCheck{Capability: v1.Capability_CAPABILITY_WAREHOUSE_FEED, Availability: state(issue), Issue: issue}
}

// checksFeed wants a check to find the connection available and to say this of its feed.
func checksFeed(t *testing.T, executor integrations.Executor, credentials map[string]string, want *v1.FeatureCheck) {
	t.Helper()
	same(t, &v1.CheckConnectionResponse{
		Access:    v1.CheckState_CHECK_STATE_AVAILABLE,
		AccountId: net.JoinHostPort(credentials["host"], credentials["port"]) + "/" + credentials["database"],
		Features:  []*v1.FeatureCheck{want},
	}, check(t, executor, credentials, example))
}

// refuses wants both a check and a load to end with the issue and to say nothing else.
func refuses(t *testing.T, executor integrations.Executor, credentials map[string]string, want *v1.Issue) {
	t.Helper()
	same(t, &v1.CheckConnectionResponse{Access: state(want), Issue: want}, check(t, executor, credentials, example))
	loads(t, executor, credentials, want)
}

// loads wants a load without rows to end with the issue, or well without one.
func loads(t *testing.T, executor integrations.Executor, credentials map[string]string, want *v1.Issue) {
	t.Helper()
	response, err := executor.LoadWarehouseTable(t.Context(), &v1.WarehouseTableTarget{
		Account: request(credentials, "").GetAccount(), Feed: example, Table: tableOf(t, "tags"),
	}, nil, nil)
	require.NoError(t, err)
	same(t, &v1.LoadWarehouseTableResponse{Issue: want}, response)
}

func TestReadsEveryVersionOfItsSettings(t *testing.T) {
	integrationstest.SettingsVersions(t, registry(t, false), clickhouse.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		credentials := maps.Clone(example.Account)
		// Nothing listens there, and the guard refuses it before a packet is sent.
		credentials["host"] = "127.0.0.1"
		refuses(t, executor, credentials, setup("host"))
	})
}

func TestRefusesAPrivateAddress(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		t.Run(host, func(t *testing.T) {
			credentials := map[string]string{"host": host, "port": "8443", "database": "feed", "username": "feed", "password": "example-password"}
			for mode, executor := range modes(t, registry(t, false)) {
				t.Run(mode, func(t *testing.T) { refuses(t, executor, credentials, setup("host")) })
			}
			t.Run("before a packet is sent", func(t *testing.T) {
				var refused error
				_, err := registry(t, false).CheckConnection(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
					ConnectDone: func(_, _ string, err error) { refused = err },
				}), request(credentials, ""))
				require.NoError(t, err)
				assert.ErrorIs(t, refused, ssrf.ErrProhibitedIP)
			})
		})
	}
}

func TestNamesTheSettingThatCannotBeRead(t *testing.T) {
	for name, c := range map[string]struct{ setting, value string }{
		"no host":                           {"host", ""},
		"a host with a path":                {"host", "https://db.example.com/"},
		"a port that is no number":          {"port", "https"},
		"the port 0":                        {"port", "0"},
		"a port past the last":              {"port", "65536"},
		"no database":                       {"database", ""},
		"a database on two lines":           {"database", "feed\nfeed"},
		"a database with a delete":          {"database", "feed\x7f"},
		"a database too long for an id":     {"database", strings.Repeat("a", 250)},
		"no username":                       {"username", ""},
		"a username with a line of its own": {"username", "feed\r\nX-Example: 1"},
		"no password":                       {"password", ""},
		"a password with a zero byte":       {"password", "example\x00password"},
	} {
		t.Run(name, func(t *testing.T) {
			// Nothing listens there, which would be another issue.
			credentials := map[string]string{"host": "127.0.0.1", "port": "1", "database": "feed", "username": "feed", "password": "example-password"}
			credentials[c.setting] = c.value
			for mode, executor := range modes(t, registry(t, true)) {
				t.Run(mode, func(t *testing.T) { refuses(t, executor, credentials, setup(c.setting)) })
			}
		})
	}
}

// answering is a server that answers every statement with a status, and with the code of an error if it has one.
func answering(status, code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if code == 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("X-ClickHouse-Exception-Code", strconv.Itoa(code))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "Code: "+strconv.Itoa(code)+". DB::Exception: ann@example.com (EXAMPLE)")
	})
}

func TestNamesTheSettingThatReachesNoServer(t *testing.T) {
	// The server was reached, and answers the login.
	reached := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: 516}
	changed := func(change func(credentials map[string]string)) func(t *testing.T) map[string]string {
		return func(t *testing.T) map[string]string {
			credentials := secured(t, answering(http.StatusForbidden, 516))
			change(credentials)
			return credentials
		}
	}
	served := func(handler http.Handler, from ...time.Time) func(t *testing.T) map[string]string {
		return func(t *testing.T) map[string]string {
			if len(from) == 0 {
				return secured(t, handler)
			}
			return secured(t, handler, certificate(t, from[0]))
		}
	}
	for name, c := range map[string]struct {
		credentials func(t *testing.T) map[string]string
		want        *v1.Issue
	}{
		"nothing is wrong":     {changed(func(map[string]string) {}), reached},
		"an unknown authority": {changed(func(credentials map[string]string) { delete(credentials, "caCertificate") }), setup("caCertificate")},
		"an unreadable certificate": {
			changed(func(credentials map[string]string) { credentials["caCertificate"] = "example" }), setup("caCertificate"),
		},
		"a certificate on one line": {changed(func(credentials map[string]string) {
			credentials["caCertificate"] = strings.ReplaceAll(credentials["caCertificate"], "\n", " ")
		}), reached},
		// No authority the member can give makes these two valid.
		"an expired certificate":      {served(answering(http.StatusForbidden, 516), time.Now().Add(-2*time.Hour)), setup("")},
		"a certificate of the future": {served(answering(http.StatusForbidden, 516), time.Now().Add(time.Hour)), setup("")},
		"a certificate that is valid": {served(answering(http.StatusForbidden, 516), time.Now().Add(-time.Minute)), reached},
		"a certificate of another host": {
			changed(func(credentials map[string]string) { credentials["host"] = "localhost" }), setup("host"),
		},
		"a name that does not exist": {
			changed(func(credentials map[string]string) { credentials["host"] = "db.example.invalid" }), setup("host"),
		},
		"the port of plain HTTP": {func(t *testing.T) map[string]string {
			plain := httptest.NewServer(answering(http.StatusForbidden, 516))
			t.Cleanup(plain.Close)
			address, err := url.Parse(plain.URL)
			require.NoError(t, err)
			credentials := secured(t, http.NotFoundHandler())
			credentials["port"] = address.Port()
			return credentials
		}, setup("port")},
		"another service":          {served(http.NotFoundHandler()), setup("host")},
		"a service that redirects": {served(http.RedirectHandler("http://127.0.0.1:1/", http.StatusFound)), setup("host")},
		"a gateway without a server": {
			served(answering(http.StatusBadGateway, 0)), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		},
		"a gateway with too many requests": {
			served(answering(http.StatusTooManyRequests, 0)), &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := c.credentials(t)
			for mode, executor := range modes(t, registry(t, true)) {
				t.Run(mode, func(t *testing.T) { refuses(t, executor, credentials, c.want) })
			}
		})
	}
}

// The codes are those of the server, whose text goes no further.
func TestSaysWhatAnErrorOfTheServerMeans(t *testing.T) {
	for code, want := range map[int]*v1.Issue{
		81: setup("database"),
		// This is what 25.3 says to a setting that it does not know.
		115: {Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED},
		164: {Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}, 452: {Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		497: {Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		192: {Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, 193: {Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		194: {Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, 516: {Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		201: {Kind: v1.IssueKind_ISSUE_KIND_THROTTLED},
		6:   {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}, 16: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		47: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}, 48: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		53: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}, 70: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		117: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}, 344: {Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		241: {Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		want.ErrorCode = int32(code)
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			credentials := secured(t, answering(http.StatusNotFound, code))
			for mode, executor := range modes(t, registry(t, true)) {
				t.Run(mode, func(t *testing.T) { refuses(t, executor, credentials, want) })
			}
		})
	}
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

func TestCutsOffAServerThatSendsTooMuch(t *testing.T) {
	for mode, executor := range modes(t, registry(t, true)) {
		t.Run(mode, func(t *testing.T) {
			var sent atomic.Int64
			part := bytes.Repeat([]byte("x"), 1<<20)
			credentials := secured(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				for range 200 {
					n, err := w.Write(part)
					sent.Add(int64(n))
					if err != nil {
						return
					}
				}
			}))
			same(t, &v1.CheckConnectionResponse{
				Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
			}, check(t, executor, credentials, ""))
			// The network holds some more than was read.
			assert.Greater(t, sent.Load(), int64(32<<20))
			assert.Less(t, sent.Load(), int64(128<<20))
		})
	}
}

func TestSaysWhatIsWrongWithTheSettings(t *testing.T) {
	// versioned is a server that says to be of this version.
	versioned := func(version string) func(db *database) {
		return func(db *database) {
			db.credentials = db.through(func(statement string) (string, bool) {
				if strings.Contains(statement, "splitByChar") {
					return strings.ReplaceAll(statement, "version()", clickhouse.Literal(version)), true
				}
				return "", true
			})
		}
	}
	unsupported := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}
	for name, c := range map[string]struct {
		change func(db *database)
		want   *v1.Issue
		// loads is whether a load goes on all the same.
		loads bool
	}{
		"nothing":           {change: func(*database) {}},
		"the oldest server": {change: versioned("26.3.1.1")},
		// A load does not ask for the version.
		"an old server":               {change: versioned("26.2.19.43"), want: unsupported, loads: true},
		"a server of the year before": {change: versioned("25.12.1.1"), want: unsupported, loads: true},
		"a wrong password": {change: func(db *database) {
			db.credentials["username"], db.credentials["password"] = db.user(), "example-wrong"
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, ErrorCode: 516}},
		"an unknown database": {
			change: func(db *database) { db.credentials["database"] = "example_missing" },
			want:   &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, ErrorCode: 81, Setting: "database"},
		},
		"a user who may only read": {change: func(db *database) {
			db.credentials["username"] = db.user("GRANT ALL ON "+db.name+".* TO NAME", "ALTER USER NAME SETTINGS readonly = 1")
			db.credentials["password"] = userPassword
		}, want: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 164}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor integrations.Executor, db *database) {
				c.change(db)
				if c.want == nil {
					checksFeed(t, executor, db.credentials, feature(nil))
					loads(t, executor, db.credentials, nil)
					return
				}
				if c.loads {
					same(t, &v1.CheckConnectionResponse{Access: state(c.want), Issue: c.want}, check(t, executor, db.credentials, example))
					loads(t, executor, db.credentials, nil)
					return
				}
				refuses(t, executor, db.credentials, c.want)
			})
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
		checksFeed(t, executor, db.credentials, feature(setup("database")))
	})
}

// user makes a user who can do nothing but what the statements give, in which NAME is its name.
func (d *database) user(statements ...string) string {
	d.t.Helper()
	name := "user_" + d.name
	d.run("CREATE USER OR REPLACE " + name + " IDENTIFIED BY " + clickhouse.Literal(userPassword))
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
		want := feature(nil)
		if len(rights) != 0 {
			want = feature(denied())
			want.MissingRights = rights
		}
		checksFeed(t, executor, db.credentials, want)
		assert.Empty(t, db.Tables())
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
					require.ErrorContains(t, err, "ACCESS_DENIED")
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
				checksFeed(t, executor, db.credentials, feature(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 452}))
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
				checksFeed(t, executor, credentials, feature(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}))
				assert.Empty(t, db.Tables())
			})
		})
	}
}

// The library reads the proxies once in a process, so the test runs itself again with one that does not exist.
func TestUsesNoProxyOfTheEnvironment(t *testing.T) {
	const again = "CLICKHOUSE_TEST_ADDRESS"
	if address := os.Getenv(again); address != "" {
		host, port, err := net.SplitHostPort(address)
		require.NoError(t, err)
		credentials := map[string]string{"host": host, "port": port, "database": "feed", "username": "feed", "password": "example-password"}
		for mode, executor := range modes(t, registry(t, true)) {
			t.Run(mode, func(t *testing.T) {
				// The certificate is refused, by its name or its authority, so it was the server that answered.
				assert.Contains(t, []string{"caCertificate", "host"}, check(t, executor, credentials, "").GetIssue().GetSetting())
			})
		}
		return
	}
	// A proxy is never used for a loopback address.
	addresses, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var own string
	for _, address := range addresses {
		if network, ok := address.(*net.IPNet); ok && own == "" && network.IP.To4() != nil && network.IP.IsGlobalUnicast() {
			own = network.IP.String()
		}
	}
	if own == "" {
		t.Skip("the machine has no address but the loopback one")
	}
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", net.JoinHostPort(own, "0"))
	require.NoError(t, err)
	front := httptest.NewUnstartedServer(http.NotFoundHandler())
	require.NoError(t, front.Listener.Close())
	front.Listener, front.Config.ErrorLog = listener, quiet
	front.StartTLS()
	t.Cleanup(front.Close)
	//nolint:gosec // The test's own binary.
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUsesNoProxyOfTheEnvironment$")
	command.Env = append(os.Environ(), again+"="+listener.Addr().String(), "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	assert.Contains(t, string(output), "PASS")
}
