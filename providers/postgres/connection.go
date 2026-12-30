package postgres

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strings"
	"time"

	"code.dny.dev/ssrf"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/databaseaccess"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// A check that names no feed has 5 seconds, and should say that the server does not answer before they are over.
	connectTimeout = 4 * time.Second
	// The server gives up before the caller does, so that no query outlives its reader.
	statementTimeout = "20s"
	// No message of the server needs more: a page is at most maxPageSize of short values.
	maxMessage = 4 << 20
	// What a server may send in one connection. A page and the names of the columns are far below it,
	// and the driver keeps much of what a hostile server sends, such as its parameters.
	maxReceived = 8 << 20
)

var errAddress = errors.New("the database's address is not allowed")

// read runs a function in a read-only transaction on a connection of its own.
func (a *Adapter) read(ctx context.Context, to account, run func(context.Context, pgx.Tx) error) error {
	// The end of this context also drops a server that keeps sending rows.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := a.connect(ctx, to, "data source import")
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

// connect opens a connection that the server shows under the name of its purpose.
func (a *Adapter) connect(ctx context.Context, to account, purpose string) (*pgx.Conn, error) {
	config, err := a.config(to)
	if err != nil {
		return nil, err
	}
	config.RuntimeParams = map[string]string{"application_name": purpose}
	ctx, connected := context.WithTimeout(ctx, connectTimeout)
	defer connected()
	return pgx.ConnectConfig(ctx, config)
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
		return databaseaccess.Limit(conn, maxReceived), nil
	}
}

func (a account) tlsConfig() (*tls.Config, error) {
	switch a.tls {
	case tlsDisabled:
		return nil, nil
	case tlsUnverified:
		//nolint:gosec // The member chose it, and the password is not sent in clear then.
		return &tls.Config{ServerName: a.host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, nil
	}
	authorities, err := databaseaccess.Authorities(a.certificate)
	if err != nil {
		return nil, err
	}
	return &tls.Config{ServerName: a.host, MinVersion: tls.VersionTLS12, RootCAs: authorities}, nil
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
		// A pooler that gives each statement to another session. It has no code of its own for that.
		case strings.Contains(server.Message, "transaction blocks not allowed"):
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		case server.Code == "3D000":
			return wrongSetting(databaseSetting)
		// An error of the table, the view or its data.
		case strings.HasPrefix(server.Code, "42"), strings.HasPrefix(server.Code, "22"):
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
		}
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
	name, unknown := errors.AsType[*net.DNSError](err)
	host, otherHost := errors.AsType[x509.HostnameError](err)
	_, invalid := errors.AsType[x509.CertificateInvalidError](err)
	_, refused := errors.AsType[*tls.CertificateVerificationError](err)
	switch {
	// A common name counts for nothing, so no host is the right one.
	case otherHost && len(host.Certificate.DNSNames)+len(host.Certificate.IPAddresses) == 0:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case unknown && name.IsNotFound, otherHost, errors.Is(err, ssrf.ErrProhibitedIP), errors.Is(err, ssrf.ErrProhibitedNetwork):
		return wrongSetting(hostSetting)
	// No authority that the member can give makes a certificate valid that has expired.
	case invalid, errors.Is(err, errTable):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	case refused, errors.Is(err, databaseaccess.ErrCertificate):
		return wrongSetting(certificateSetting)
	// The library has no values for the last two.
	case errors.Is(err, errAddress), strings.Contains(err.Error(), "server refused TLS connection"), strings.Contains(err.Error(), "authentication method requirement"):
		return wrongSetting(tlsSetting)
	}
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}
