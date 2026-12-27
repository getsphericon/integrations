package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"code.dny.dev/ssrf"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// A check has 5 seconds, and should say that the server does not answer before they are over.
	connectTimeout = 4 * time.Second
	// The server gives up before the caller does, so that no query outlives its reader.
	statementTimeout = "20s"
	// No message of the server needs more: a page is at most maxPageSize of short values.
	maxMessage = 4 << 20
	// What a server may send in one connection. A page and the names of the columns are far below it,
	// and the driver keeps much of what a hostile server sends, such as its parameters.
	maxReceived = 8 << 20
)

var (
	errAddress     = errors.New("the database's address is not allowed")
	errReceived    = errors.New("the database sent too much")
	errCertificate = errors.New("the CA certificate cannot be read")
	pemCertificate = regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----(.*?)-----END CERTIFICATE-----`)
)

// read runs a function in a read-only transaction on a connection of its own.
func (a *Adapter) read(ctx context.Context, to account, run func(context.Context, pgx.Tx) error) error {
	config, err := a.config(to)
	if err != nil {
		return err
	}
	// The end of this context also drops a server that keeps sending rows.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	connecting, connected := context.WithTimeout(ctx, connectTimeout)
	conn, err := pgx.ConnectConfig(connecting, config)
	connected()
	if err != nil {
		return err
	}
	// The transaction ends with its connection: it changed nothing.
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	// Set in the transaction and not at the start of the session, which a connection pooler refuses.
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true), set_config('TimeZone', 'UTC', true),
		set_config('DateStyle', 'ISO', true), set_config('client_encoding', 'UTF8', true)`, statementTimeout); err != nil {
		return err
	}
	return run(ctx, tx)
}

func (a *Adapter) config(to account) (*pgx.ConnConfig, error) {
	// A config has to come from ParseConfig, which also reads the process's PG* variables and the files
	// of its home directory: each value they could set is replaced here or below. PGSERVICE alone cannot be.
	config, err := pgx.ParseConfig("host=localhost port=5432 user=none password=none sslmode=disable sslnegotiation=postgres sslcertmode=disable " +
		"sslcert='' sslkey='' sslrootcert='' sslpassword='' connect_timeout=0 target_session_attrs=any channel_binding=prefer require_auth='' " +
		"min_protocol_version=3.0 max_protocol_version=3.0")
	if err != nil {
		return nil, err
	}
	config.Host, config.Port, config.Database, config.User, config.Password = to.host, to.port, to.database, to.user, to.password
	config.Fallbacks, config.ValidateConnect, config.AfterConnect = nil, nil, nil
	config.RuntimeParams = map[string]string{"application_name": "data source import"}
	config.ConnectTimeout = connectTimeout
	config.MaxProtocolMessageBodyLen = maxMessage
	// A named prepared statement does not live through a connection pooler.
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	config.StatementCacheCapacity, config.DescriptionCacheCapacity = 0, 0
	config.RequireAuth = ""
	if config.TLSConfig, err = to.tlsConfig(); err != nil {
		return nil, err
	}
	if to.tls != tlsVerified {
		// Whoever poses as the server must not be told the password.
		config.RequireAuth = "none,md5,scram-sha-256"
	}
	config.DialFunc = a.dialer(to.tls == tlsDisabled)
	return config, nil
}

// dialer connects to what the deployment allows. The address connected to decides, after the name is
// looked up.
func (a *Adapter) dialer(unencrypted bool) pgconn.DialFunc {
	dialer := &net.Dialer{Timeout: connectTimeout}
	if !a.allowPrivate {
		dialer.Control = a.guard.Safe
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if unencrypted && a.guard.Safe("tcp4", conn.RemoteAddr().String(), nil) == nil {
			_ = conn.Close()
			return nil, errAddress
		}
		limited := &limitedConn{Conn: conn}
		limited.left.Store(maxReceived)
		return limited, nil
	}
}

// limitedConn ends a connection that sends more than its limit.
type limitedConn struct {
	net.Conn
	left atomic.Int64
}

func (c *limitedConn) Read(p []byte) (int, error) {
	left := c.left.Load()
	if left <= 0 {
		_ = c.Close()
		return 0, errReceived
	}
	n, err := c.Conn.Read(p[:min(int64(len(p)), left)])
	c.left.Add(-int64(n))
	return n, err
}

func (a account) tlsConfig() (*tls.Config, error) {
	switch a.tls {
	case tlsDisabled:
		return nil, nil
	case tlsUnverified:
		//nolint:gosec // The member chose it, and the password is not sent in clear then.
		return &tls.Config{ServerName: a.host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, nil
	}
	config := &tls.Config{ServerName: a.host, MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(a.certificate) == "" {
		return config, nil
	}
	// A form's field can turn the line breaks of a pasted certificate into spaces.
	config.RootCAs = x509.NewCertPool()
	blocks := pemCertificate.FindAllStringSubmatch(a.certificate, -1)
	for _, block := range blocks {
		der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(block[1]), ""))
		if err != nil {
			return nil, errCertificate
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, errCertificate
		}
		config.RootCAs.AddCert(certificate)
	}
	if len(blocks) == 0 {
		return nil, errCertificate
	}
	return config, nil
}

// issueOf says what an error means for the member. Its text may hold values of the database, so it
// goes no further.
func issueOf(err error) *v1.Issue {
	if server, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		// Class 28: the login was refused, by its password or by the server's list of clients.
		case strings.HasPrefix(server.Code, "28"):
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
		case server.Code == "42501":
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		// The database does not exist, or a class 42 or 22 error of the table, the view or its data.
		case server.Code == "3D000", strings.HasPrefix(server.Code, "42"), strings.HasPrefix(server.Code, "22"):
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		}
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	if name, ok := errors.AsType[*net.DNSError](err); ok && name.IsNotFound {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	for _, setup := range []error{errAddress, errCertificate, errTable, ssrf.ErrProhibitedIP, ssrf.ErrProhibitedNetwork} {
		if errors.Is(err, setup) {
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		}
	}
	// The library has no values for these two.
	if text := err.Error(); strings.Contains(text, "server refused TLS connection") || strings.Contains(text, "authentication method requirement") {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	}
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}
