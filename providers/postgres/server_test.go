package postgres_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/jackc/pgx/v5/pgproto3"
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
	if err != nil {
		t.Fatal(err)
	}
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
	_, port, _ := net.SplitHostPort(listener.Addr().String())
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
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber, template.IsCA, template.BasicConstraintsValid = big.NewInt(1), true, true
	template.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func refusal(code string) []pgproto3.BackendMessage {
	return []pgproto3.BackendMessage{&pgproto3.ErrorResponse{Severity: "FATAL", Code: code, Message: `password of "sync" is example-password`}}
}

func TestSaysWhyTheServerRefuses(t *testing.T) {
	for code, want := range map[string]v1.IssueKind{
		"28P01": v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		"28000": v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		"3D000": v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
		"42501": v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		"53300": v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
		"57P03": v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE,
	} {
		t.Run(code, func(t *testing.T) {
			credentials := server{answer: refusal(code)}.listen(t)
			credentials["tls"] = "disable"
			each(t, true, func(t *testing.T, executor integrations.Executor) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != want || strings.Contains(report.String(), "example-password") {
					t.Fatalf("report = %v", report)
				}
			})
		})
	}
}

func TestSecuresTheConnection(t *testing.T) {
	certificate, pemText := selfSigned(t)
	reached := v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS // The server's answer to the login.
	setup := v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	secured := server{certificate: &certificate, answer: refusal("28P01")}
	plain := server{answer: refusal("28P01")}
	for name, c := range map[string]struct {
		server server
		change map[string]string
		want   v1.IssueKind
	}{
		"unknown authority":      {secured, nil, setup},
		"known authority":        {secured, map[string]string{"caCertificate": pemText}, reached},
		"certificate on a line":  {secured, map[string]string{"caCertificate": strings.ReplaceAll(pemText, "\n", " ")}, reached},
		"unreadable certificate": {secured, map[string]string{"caCertificate": "example"}, setup},
		"not checked":            {secured, map[string]string{"tls": "unverified"}, reached},
		"server without TLS":     {plain, nil, setup},
		"not checked, no TLS":    {plain, map[string]string{"tls": "unverified"}, setup},
		"no encryption":          {plain, map[string]string{"tls": "disable"}, reached},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := c.server.listen(t)
			maps.Copy(credentials, c.change)
			each(t, true, func(t *testing.T, executor integrations.Executor) {
				if report := check(t, executor, credentials); report.GetIssue().GetKind() != c.want {
					t.Fatalf("report = %v", report)
				}
			})
		})
	}
}

func TestKeepsThePasswordFromAServerItCannotTell(t *testing.T) {
	certificate, pemText := selfSigned(t)
	for mode, sent := range map[string]bool{"verify": true, "unverified": false} {
		t.Run(mode, func(t *testing.T) {
			passwords := make(chan string, 1)
			credentials := server{certificate: &certificate, answer: []pgproto3.BackendMessage{&pgproto3.AuthenticationCleartextPassword{}}, passwords: passwords}.listen(t)
			credentials["tls"], credentials["caCertificate"] = mode, pemText
			check(t, registry(t, true), credentials)
			select {
			case <-passwords:
				if !sent {
					t.Fatal("the password was sent in clear")
				}
			case <-time.After(300 * time.Millisecond):
				if sent {
					t.Fatal("the password was not sent")
				}
			}
		})
	}
}

func TestRefusesSettingsThatNameNoDatabase(t *testing.T) {
	good := map[string]string{"host": "127.0.0.1", "port": "1", "database": "shop", "username": "sync", "password": "example-password", "tls": "unverified"}
	for name, change := range map[string]map[string]string{
		"socket": {"host": "/var/run/postgresql"}, "several hosts": {"host": "a.example.com,b.example.com"}, "port": {"port": "70000"},
		"zero byte": {"database": "shop\x00options"}, "tls": {"tls": "prefer"}, "no encryption": {"tls": "disable"}, "no password": {"password": ""},
	} {
		t.Run(name, func(t *testing.T) {
			credentials := maps.Clone(good)
			maps.Copy(credentials, change)
			if report := check(t, registry(t, false), credentials); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
				t.Fatalf("report = %v", report)
			}
		})
	}
}

func TestCutsOffAServerThatSendsTooMuch(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	sent := make(chan int, 1)
	go func() {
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
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	report := check(t, registry(t, true), map[string]string{
		"host": "127.0.0.1", "port": port, "database": "shop", "username": "sync", "password": "example-password", "tls": "disable",
	})
	if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		t.Errorf("report = %v", report)
	}
	// The network holds some more than was read.
	if total := <-sent; total > 50<<20 {
		t.Errorf("the server could send %d bytes", total)
	}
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
	if report := check(t, registry(t, true), credentials); report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
		t.Fatalf("report = %v", report)
	}
}

func TestTakesTheNamesOfAPrivateNetwork(t *testing.T) {
	executor := registry(t, true)
	for host, want := range map[string]v1.IssueKind{
		// Another account is refused once the settings are read, before anything is connected to.
		"shop_db_1": v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, "ab--c.example.com": v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		"db.example.com.": v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS,
		"db example":      v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,
	} {
		page := read(t, executor, &v1.ReadImportPageRequest{
			Account: &v1.Account{
				ProviderId: "postgres", SettingsVersion: 1, Id: "elsewhere:1/shop",
				Access: integrations.ByCredentials(map[string]string{"host": host, "port": "1", "database": "shop", "username": "sync", "password": "example-password", "tls": "verify"}),
			},
			StreamId: "customers", SyncMode: "all",
			Parameters: map[string]string{"table": "people"},
		})
		if page.GetIssue().GetKind() != want {
			t.Errorf("%q: %s", host, page.GetIssue().GetKind())
		}
	}
}

func TestStopsWithItsCaller(t *testing.T) {
	credentials := server{passwords: make(chan string, 1)}.listen(t) // It never answers.
	credentials["tls"] = "disable"
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := registry(t, true).CheckConnection(ctx, &v1.CheckConnectionRequest{Account: &v1.Account{ProviderId: "postgres", SettingsVersion: 1, Access: integrations.ByCredentials(credentials)}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestSettingsVersions(t *testing.T) {
	integrationstest.SettingsVersions(t, registry(t, false), "postgres", func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		credentials := maps.Clone(example.Account)
		// Nothing listens there, and the guard refuses it before a packet is sent.
		credentials["host"] = "127.0.0.1"
		report := check(t, executor, credentials)
		if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Fatalf("version %d: %v", version, report)
		}
	})
}
