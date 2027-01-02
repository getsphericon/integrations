package postgres_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http/httptrace"
	"strconv"
	"strings"
	"testing"
	"time"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/postgres"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// server is the start of a PostgreSQL session, up to the server's answer to the login.
type server struct {
	certificate *tls.Certificate // None refuses TLS.
	answer      []pgproto3.BackendMessage
	// passwords gets what a client sent as its password.
	passwords chan string
}

func (s server) listen(t *testing.T) map[string]string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return map[string]string{"host": "127.0.0.1", "port": port, "database": "shop", "username": "sync", "password": "example-password", "tls": "verify"}
}

func (s server) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	backend := pgproto3.NewBackend(conn, conn)
	message, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := message.(*pgproto3.SSLRequest); ok {
		if s.certificate == nil {
			_, _ = io.WriteString(conn, "N")
			return
		}
		_, _ = io.WriteString(conn, "S")
		secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*s.certificate}, MinVersion: tls.VersionTLS12})
		backend = pgproto3.NewBackend(secured, secured)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
	}
	for _, message := range s.answer {
		backend.Send(message)
	}
	if backend.Flush() != nil || s.passwords == nil {
		return
	}
	_ = backend.SetAuthType(pgproto3.AuthTypeCleartextPassword)
	if reply, err := backend.Receive(); err == nil {
		if password, ok := reply.(*pgproto3.PasswordMessage); ok {
			s.passwords <- password.Password
		}
	}
}

// selfSigned is a certificate of 127.0.0.1 and its PEM.
func selfSigned(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	return selfSignedFrom(t, time.Now().Add(-time.Hour))
}

// selfSignedFrom is one that is valid for two hours from then on.
func selfSignedFrom(t *testing.T, from time.Time) (tls.Certificate, string) {
	t.Helper()
	return signed(t, &x509.Certificate{NotBefore: from, NotAfter: from.Add(2 * time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}})
}

// signed is the certificate of a template that is its own authority.
func signed(t *testing.T, template *x509.Certificate) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template.SerialNumber, template.IsCA, template.BasicConstraintsValid = big.NewInt(1), true, true
	template.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func refusal(code string) []pgproto3.BackendMessage {
	return []pgproto3.BackendMessage{&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: `password of "sync" is example-password`}}
}

func TestSaysWhyTheServerRefuses(t *testing.T) {
	for code, want := range map[string]*v1.Issue{
		"28P01": refusedLogin(),
		"28000": refusedLogin(),
		"3D000": setup("database"),
		"42501": denied(),
		"42P01": setup(""),
		"22012": setup(""),
		"53300": unavailable(),
		"57P03": unavailable(),
	} {
		t.Run(code, func(t *testing.T) {
			credentials := server{answer: refusal(code)}.listen(t)
			credentials["tls"] = "disable"
			each(t, true, func(t *testing.T, executor integrations.Executor) { refuses(t, executor, credentials, want) })
		})
	}
}

func TestSecuresTheConnection(t *testing.T) {
	certificate, pemText := selfSigned(t)
	reached := refusedLogin() // The server's answer to the login.
	secured := server{certificate: &certificate, answer: refusal("28P01")}
	plain := server{answer: refusal("28P01")}
	for name, c := range map[string]struct {
		server server
		change map[string]string
		want   *v1.Issue
	}{
		"unknown authority":      {secured, nil, setup("caCertificate")},
		"known authority":        {secured, map[string]string{"caCertificate": pemText}, reached},
		"certificate on a line":  {secured, map[string]string{"caCertificate": strings.ReplaceAll(pemText, "\n", " ")}, reached},
		"unreadable certificate": {secured, map[string]string{"caCertificate": "example"}, setup("caCertificate")},
		"not checked":            {secured, map[string]string{"tls": "unverified"}, reached},
		"server without TLS":     {plain, nil, setup("tls")},
		"not checked, no TLS":    {plain, map[string]string{"tls": "unverified"}, setup("tls")},
		"no encryption":          {plain, map[string]string{"tls": "disable"}, reached},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := c.server.listen(t)
			maps.Copy(credentials, c.change)
			each(t, true, func(t *testing.T, executor integrations.Executor) { refuses(t, executor, credentials, c.want) })
		})
	}
}

func TestKeepsThePasswordFromAServerItCannotTell(t *testing.T) {
	certificate, pemText := selfSigned(t)
	for mode, c := range map[string]struct {
		certificate *tls.Certificate
		sent        bool
		want        *v1.Issue
	}{
		// The server takes the password and goes away.
		"verify": {&certificate, true, unavailable()},
		// The adapter refuses to send it in clear.
		"unverified": {&certificate, false, setup("tls")},
		"disable":    {nil, false, setup("tls")},
	} {
		t.Run(mode, func(t *testing.T) {
			each(t, true, func(t *testing.T, executor integrations.Executor) {
				passwords := make(chan string, 1)
				credentials := server{certificate: c.certificate, answer: []pgproto3.BackendMessage{&pgproto3.AuthenticationCleartextPassword{}}, passwords: passwords}.listen(t)
				credentials["tls"], credentials["caCertificate"] = mode, pemText
				refuses(t, executor, credentials, c.want)
				var got []string
				select {
				case password := <-passwords:
					got = append(got, password)
				case <-time.After(300 * time.Millisecond):
				}
				if c.sent {
					assert.Equal(t, []string{"example-password"}, got)
				} else {
					assert.Empty(t, got)
				}
			})
		})
	}
}

func TestRefusesSettingsThatNameNoDatabase(t *testing.T) {
	for name, c := range map[string]struct {
		change map[string]string
		want   *v1.Issue
	}{
		// The settings are read, and only the address is refused.
		"nothing":                   {nil, setup("host")},
		"socket":                    {map[string]string{"host": "/var/run/postgresql"}, setup("")},
		"several hosts":             {map[string]string{"host": "a.example.com,b.example.com"}, setup("")},
		"no host":                   {map[string]string{"host": ""}, setup("")},
		"port":                      {map[string]string{"port": "70000"}, setup("")},
		"the port 0":                {map[string]string{"port": "0"}, setup("")},
		"zero byte":                 {map[string]string{"database": "shop\x00options"}, setup("")},
		"zero byte in the username": {map[string]string{"username": "sync\x00options"}, setup("")},
		"zero byte in the password": {map[string]string{"password": "example\x00password"}, setup("")},
		"tls":                       {map[string]string{"tls": "prefer"}, setup("")},
		"no encryption":             {map[string]string{"tls": "disable"}, setup("")},
		"no database":               {map[string]string{"database": ""}, setup("")},
		"no username":               {map[string]string{"username": ""}, setup("")},
		"no password":               {map[string]string{"password": ""}, setup("")},
		"too long for an id":        {map[string]string{"database": strings.Repeat("a", 250)}, setup("")},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := map[string]string{"host": "127.0.0.1", "port": "1", "database": "shop", "username": "sync", "password": "example-password", "tls": "unverified"}
			maps.Copy(credentials, c.change)
			each(t, false, func(t *testing.T, executor integrations.Executor) { refuses(t, executor, credentials, c.want) })
		})
	}
}

func TestRefusesAPrivateAddress(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254"} {
		t.Run(host, func(t *testing.T) {
			credentials := map[string]string{
				"host": host, "port": "5432", "database": "shop", "username": "sync", "password": "example-password", "tls": "verify", "schema": "feed",
			}
			each(t, false, func(t *testing.T, executor integrations.Executor) {
				refuses(t, executor, credentials, setup("host"))
				tables := warehouse.Tables()
				load, err := executor.LoadWarehouseTable(t.Context(), &v1.WarehouseTableTarget{
					Account: request(credentials, "").GetAccount(), Feed: example, Table: tables[0],
				}, nil, nil)
				require.NoError(t, err)
				same(t, &v1.LoadWarehouseTableResponse{Issue: setup("host")}, load)
			})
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

func TestCutsOffAServerThatSendsTooMuch(t *testing.T) {
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		sent := make(chan int, 1)
		go func() {
			defer close(sent)
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			backend := pgproto3.NewBackend(conn, conn)
			if _, err := backend.ReceiveStartupMessage(); err != nil {
				return
			}
			value, total := strings.Repeat("x", 1<<20), 0
			for i := range 200 {
				backend.Send(&pgproto3.ParameterStatus{Name: "p" + strconv.Itoa(i), Value: value})
				if backend.Flush() != nil {
					break
				}
				total += len(value)
			}
			sent <- total
		}()
		_, port, err := net.SplitHostPort(listener.Addr().String())
		require.NoError(t, err)
		refuses(t, executor, map[string]string{
			"host": "127.0.0.1", "port": port, "database": "shop", "username": "sync", "password": "example-password", "tls": "disable",
		}, unavailable())
		total, connected := <-sent
		require.True(t, connected)
		// The network holds some more than was read.
		assert.LessOrEqual(t, total, 50<<20)
	})
}

func TestTheProcessSettingsHaveNoEffect(t *testing.T) {
	certificate, pemText := selfSigned(t)
	credentials := server{certificate: &certificate, answer: refusal("28P01")}.listen(t)
	credentials["caCertificate"] = pemText
	for name, value := range map[string]string{
		"PGHOST": "/nowhere", "PGPORT": "1,2,3", "PGSSLMODE": "example", "PGSSLNEGOTIATION": "direct", "PGSSLROOTCERT": "/nowhere/root.crt",
		"PGSSLCERT": "/nowhere/client.crt", "PGSSLKEY": "/nowhere/client.key", "PGSSLCERTMODE": "require", "PGCHANNELBINDING": "require",
		"PGCONNECT_TIMEOUT": "example", "PGTARGETSESSIONATTRS": "example", "PGREQUIREAUTH": "example", "PGMINPROTOCOLVERSION": "3.2",
		"PGMAXPROTOCOLVERSION": "example", "PGOPTIONS": "-c example=1",
	} {
		t.Setenv(name, value)
	}
	each(t, true, func(t *testing.T, executor integrations.Executor) { refuses(t, executor, credentials, refusedLogin()) })
}

func TestTakesTheNamesOfAPrivateNetwork(t *testing.T) {
	for host, want := range map[string]*v1.Issue{
		// Another account is refused once the settings are read, before anything is connected to.
		"shop_db_1": refusedLogin(), "ab--c.example.com": refusedLogin(), "db.example.com.": refusedLogin(),
		"db example": setup(""),
	} {
		t.Run(host, func(t *testing.T) {
			each(t, true, func(t *testing.T, executor integrations.Executor) {
				same(t, &v1.ReadImportPageResponse{Issue: want}, read(t, executor, &v1.ReadImportPageRequest{
					Account: &v1.Account{
						ProviderId: postgres.ID, SettingsVersion: postgres.SettingsVersion, Id: "elsewhere:1/shop",
						Access: integrations.ByCredentials(map[string]string{"host": host, "port": "1", "database": "shop", "username": "sync", "password": "example-password", "tls": "verify"}),
					},
					StreamId: "customers", SyncMode: "all",
					Parameters: map[string]string{"table": "people"},
				}))
			})
		})
	}
}

func TestStopsWithItsCaller(t *testing.T) {
	credentials := server{passwords: make(chan string, 1)}.listen(t) // It never answers.
	credentials["tls"] = "disable"
	each(t, true, func(t *testing.T, executor integrations.Executor) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := executor.CheckConnection(ctx, request(credentials, ""))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestSettingsVersions(t *testing.T) {
	integrationstest.SettingsVersions(t, registry(t, false), postgres.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		credentials := maps.Clone(example.Account)
		// Nothing listens there, and the guard refuses it before a packet is sent.
		credentials["host"] = "127.0.0.1"
		refuses(t, executor, credentials, setup("host"))
	})
}
