package clickhouse_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/clickhouse"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// database is an empty database of a real server, which the test asks over plain HTTP and the adapter over TLS.
type database struct {
	t           testing.TB
	name        string
	server      *url.URL
	credentials map[string]string
}

// newDatabase makes a database on the server of CLICKHOUSE_TEST_URL and drops it with the test. CI always has a
// server.
func newDatabase(t testing.TB) *database {
	t.Helper()
	raw := os.Getenv("CLICKHOUSE_TEST_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			require.FailNow(t, "CLICKHOUSE_TEST_URL is not set")
		}
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	server, err := url.Parse(raw)
	if err != nil {
		// The error would show the password.
		require.FailNow(t, "CLICKHOUSE_TEST_URL is not a URL")
	}
	db := &database{t: t, name: "feed_" + strings.ToLower(rand.Text()), server: server}
	password, _ := server.User.Password()
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(&url.URL{Scheme: server.Scheme, Host: server.Host})
	}}
	// The end of a call breaks its connection, which the proxy would write about.
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }
	db.credentials = secured(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// By default the front closes a request's body when its answer starts. The proxy may still have to read
		// that body's end, and an error there makes it cut the server's answer short.
		assert.NoError(t, http.NewResponseController(w).EnableFullDuplex())
		proxy.ServeHTTP(w, r)
	}))
	db.credentials["database"], db.credentials["username"], db.credentials["password"] = db.name, server.User.Username(), password
	db.run("CREATE DATABASE " + db.name)
	t.Cleanup(func() { db.run("DROP DATABASE " + db.name) })
	return db
}

// secured is a server with a certificate of its own, and the settings that reach it.
func secured(t testing.TB, handler http.Handler, own ...tls.Certificate) map[string]string {
	t.Helper()
	front := httptest.NewUnstartedServer(handler)
	front.TLS = &tls.Config{Certificates: own, MinVersion: tls.VersionTLS12}
	front.Config.ErrorLog = quiet
	front.StartTLS()
	t.Cleanup(front.Close)
	address, err := url.Parse(front.URL)
	require.NoError(t, err)
	return map[string]string{
		"host": address.Hostname(), "port": address.Port(), "database": "feed", "username": "feed", "password": "example-password",
		"caCertificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})),
	}
}

// certificate is one of 127.0.0.1 that is its own authority, valid for an hour from then on.
func certificate(t testing.TB, from time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: from, NotAfter: from.Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// ask runs a statement as the server's administrator, or as user, and returns the answer or the server's error. It fails
// no test, so that the handler of a server can call it.
func (d *database) ask(user, statement string) (string, error) {
	d.t.Helper()
	address := url.URL{Scheme: d.server.Scheme, Host: d.server.Host, RawQuery: url.Values{
		"database": {d.name}, "wait_end_of_query": {"1"}, "mutations_sync": {"2"},
		"output_format_json_quote_64bit_integers": {"0"}, "output_format_json_quote_decimals": {"1"},
	}.Encode()}
	if strings.HasPrefix(statement, "CREATE DATABASE") {
		address.RawQuery = ""
	}
	// The test's own context has ended when its database is dropped.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.t.Context()), time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address.String(), strings.NewReader(statement))
	if err != nil {
		return "", err
	}
	password, _ := d.server.User.Password()
	request.SetBasicAuth(d.server.User.Username(), password)
	if user != "" {
		request.SetBasicAuth(user, userPassword)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", errors.New(string(answer))
	}
	return strings.TrimSuffix(string(answer), "\n"), nil
}

const userPassword = "example-password"

// run is ask for a statement that has to succeed.
func (d *database) run(statement string) string {
	d.t.Helper()
	answer, err := d.ask("", statement)
	require.NoError(d.t, err, statement)
	return answer
}

// runBetween is run for the handler of a server, which must not stop the test.
func (d *database) runBetween(statement string) {
	d.t.Helper()
	_, err := d.ask("", statement)
	assert.NoError(d.t, err, statement)
}

func (d *database) Connection() *v1.WarehouseTableTarget {
	return &v1.WarehouseTableTarget{Account: &v1.Account{ProviderId: clickhouse.ID, SettingsVersion: clickhouse.SettingsVersion, Access: integrations.ByCredentials(d.credentials)}}
}

func (d *database) Tables() []string {
	d.t.Helper()
	return strings.Fields(d.run("SELECT name FROM system.tables WHERE database = currentDatabase() ORDER BY name"))
}

func (d *database) Rows(table string) []map[string]any {
	d.t.Helper()
	// The Events and the views over them are read without FINAL. The setting adds it.
	rows, err := d.query("SELECT * FROM " + clickhouse.Identifier(table) + " ORDER BY id SETTINGS final = 1")
	if err != nil && strings.Contains(err.Error(), "UNKNOWN_TABLE") {
		return nil
	}
	require.NoError(d.t, err)
	return rows
}

// query reads rows with values of the types warehouse.Values names.
func (d *database) query(statement string) ([]map[string]any, error) {
	d.t.Helper()
	answer, err := d.ask("", statement+" FORMAT JSONCompactEachRowWithNamesAndTypes")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(answer))
	var names, types []string
	require.NoError(d.t, decoder.Decode(&names))
	require.NoError(d.t, decoder.Decode(&types))
	var rows []map[string]any
	for decoder.More() {
		var values []json.RawMessage
		require.NoError(d.t, decoder.Decode(&values))
		require.Len(d.t, values, len(names))
		row := make(map[string]any, len(names))
		for i, name := range names {
			row[name] = d.value(types[i], values[i])
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (d *database) value(kind string, raw json.RawMessage) any {
	d.t.Helper()
	if nullable, ok := strings.CutPrefix(kind, "Nullable("); ok {
		if bytes.Equal(raw, []byte("null")) {
			return nil
		}
		kind = strings.TrimSuffix(nullable, ")")
	}
	switch {
	case kind == "Int64":
		return decoded[int64](d.t, raw)
	case kind == "Bool":
		return decoded[bool](d.t, raw)
	case kind == "Float64":
		return decoded[float64](d.t, raw)
	case kind == "String", strings.HasPrefix(kind, "Decimal(38, 9)"):
		return decoded[string](d.t, raw)
	case strings.HasPrefix(kind, "JSON"):
		return raw
	case kind == "Array(Int64)":
		return decoded[[]int64](d.t, raw)
	case strings.HasPrefix(kind, "Array(JSON"):
		return decoded[[]json.RawMessage](d.t, raw)
	case kind == "DateTime64(6, 'UTC')", kind == "Date32":
		layout := map[string]string{"Date32": time.DateOnly}[kind]
		if layout == "" {
			layout = "2006-01-02 15:04:05.000000"
		}
		moment, err := time.Parse(layout, decoded[string](d.t, raw))
		require.NoError(d.t, err)
		return moment
	}
	require.FailNow(d.t, "a value of an unknown type", kind)
	return nil
}

func decoded[T any](t testing.TB, raw json.RawMessage) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal(raw, &value))
	return value
}

func (d *database) MakeTable(name string) {
	d.t.Helper()
	d.run("CREATE TABLE " + clickhouse.Identifier(name) + " (id Int64) ENGINE = MergeTree ORDER BY id")
	d.run("INSERT INTO " + clickhouse.Identifier(name) + " VALUES (7)")
}

func (d *database) MakeView(name, table string) {
	d.t.Helper()
	d.run("CREATE VIEW " + clickhouse.Identifier(name) + " AS SELECT id FROM " + clickhouse.Identifier(table))
}

// Drop leaves the view in front of the rows, if there is one.
func (d *database) Drop(table string) {
	d.t.Helper()
	if slices.Contains(d.Tables(), table+"__internal") {
		table += "__internal"
	}
	d.run("DROP TABLE " + clickhouse.Identifier(table))
}

// Hold has the server wait 2.8 seconds before each insert, as it does with too many parts to merge: longer than
// the suite's call lasts, and over before the suite looks.
func (d *database) Hold(table string) (release func()) {
	d.t.Helper()
	d.run("ALTER TABLE " + clickhouse.Identifier(table) + " MODIFY SETTING parts_to_delay_insert = 1, min_delay_to_insert_ms = 2800, max_delay_to_insert = 3")
	return func() {
		d.run("ALTER TABLE " + clickhouse.Identifier(table) + " RESET SETTING parts_to_delay_insert, min_delay_to_insert_ms, max_delay_to_insert")
	}
}

func TestHoldsToTheContract(t *testing.T) {
	integrationstest.WarehouseSuite(t, clickhouse.New(true), func(t testing.TB) integrationstest.TestedDatabase { return newDatabase(t) })
}
