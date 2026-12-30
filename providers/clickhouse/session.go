package clickhouse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"code.dny.dev/ssrf"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/databaseaccess"
)

const (
	// A check that names no feed has 5 seconds, and should say that the server does not answer before they are over.
	connectTimeout = 4 * time.Second
	// What a server may send in one connection. The largest answer is a list of ids.
	maxReceived = 64 << 20
	// A statement ends at least this long before its call.
	statementMargin = 250 * time.Millisecond
)

// settings go with every statement. Each replaces a default, or a value the user's own profile may have.
var settings = clickhouse.Settings{
	// Without it a statement that fails late is answered with a success:
	// https://clickhouse.com/docs/concepts/features/connect-to-clickhouse/protocols/http
	"wait_end_of_query": 1,
	// A statement past its limit fails. The other value would report a part of the work as a success.
	"timeout_overflow_mode": "throw",
	// The rows are in the table when the insert is answered, and no later than the limit.
	"async_insert": 0,
	// The server drops an insert whose very rows it has seen before, and so a row sent again after its removal:
	// https://clickhouse.com/docs/concepts/features/operations/insert/deduplicating-inserts-on-retries
	"deduplicate_insert": "disable",
	// A removal is answered when the rows are gone in every replica.
	"lightweight_deletes_sync": 2,
	// One replica answers for what another has written.
	"select_sequential_consistency": 1,
	// A text that looks like a date stays a text in a JSON column.
	"input_format_try_infer_dates":     0,
	"input_format_try_infer_datetimes": 0,
	// {"a.b":1,"a":{"b":2}} names one path twice. The first value is kept, and the insert does not fail.
	"type_json_skip_duplicated_paths": 1,

	// From here on each is the server's own default, for a user whose profile has another value.

	// A removal by Contact reads which rows have older versions. With FINAL everywhere it would find none.
	"final": 0,
	// It has to read all of them, and a limit on a part of a query that is only cut short would hide the rest.
	"limit":                    0,
	"set_overflow_mode":        "throw",
	"distinct_overflow_mode":   "throw",
	"result_overflow_mode":     "throw",
	"read_overflow_mode":       "throw",
	"read_overflow_mode_leaf":  "throw",
	"additional_table_filters": "{}",
	// With 0 its FINAL misses a newer version that the index leaves out, and takes a row for the Contact's
	// that is not any more.
	"use_skip_indexes_if_final_exact_mode": 1,
	// The older analyzer cannot read a property the way the views do.
	"enable_analyzer": 1,
	// The cache refuses a query that reads the system's tables.
	"use_query_cache": 0,
	// A column can be empty only where its type says so, and a key never.
	"data_type_default_nullable": 0,
	// JSON keeps "12" as a text, 1 in [1,"a"] as a number, and a key with a dot as a path.
	"input_format_json_try_infer_numbers_from_strings":                       0,
	"input_format_json_infer_array_of_dynamic_from_array_of_different_types": 1,
	"json_type_escape_dots_in_keys":                                          0,
}

// session speaks to one database.
type session struct {
	conn driver.Conn
}

// open connects at the first statement.
func (a *Adapter) open(to account) (*session, error) {
	authorities, err := databaseaccess.Authorities(to.certificate)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: connectTimeout}
	if !a.allowPrivate {
		// The address connected to decides, after the name is looked up.
		dialer.Control = a.guard.Safe
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Protocol: clickhouse.HTTP,
		Addr:     []string{to.address()},
		Auth:     clickhouse.Auth{Database: to.database, Username: to.user, Password: to.password},
		TLS:      &tls.Config{ServerName: to.host, MinVersion: tls.VersionTLS12, RootCAs: authorities},
		DialContext: func(ctx context.Context, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "tcp", address)
			if err != nil {
				return nil, err
			}
			return databaseaccess.Limit(conn, maxReceived), nil
		},
		TransportFunc: func(transport *http.Transport) (http.RoundTripper, error) {
			// A proxy of the environment would be told where the customers' databases are, and the guard would
			// look at the proxy's address in place of theirs.
			transport.Proxy = nil
			return transport, nil
		},
		Settings:    settings,
		DialTimeout: connectTimeout,
		// An answer comes when the statement is over, which the call's own deadline limits.
		ReadTimeout:  integrations.MaxCallDuration,
		MaxOpenConns: 1, MaxIdleConns: 1,
	})
	if err != nil {
		return nil, err
	}
	return &session{conn: conn}, nil
}

func (s *session) close() { _ = s.conn.Close() }

// limits end a query, an insert or a delete at the server after this time:
// https://clickhouse.com/docs/reference/settings/session-settings/max-execution
// A statement that only makes, alters, renames or drops a table takes no notice of the first.
func limits(left time.Duration) clickhouse.Settings {
	seconds := strconv.FormatFloat(left.Seconds(), 'f', 3, 64)
	// A change of a table waits for the changes before it, and that wait has a limit of its own.
	return clickhouse.Settings{"max_execution_time": seconds, "lock_acquire_timeout": seconds}
}

// limited gives a statement the limits that end it by the deadline of ctx also when the connection is lost.
func limited(ctx context.Context, more clickhouse.Settings, options ...clickhouse.QueryOption) (context.Context, error) {
	left := integrations.MaxCallDuration
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	// The server takes 0.000 for no limit at all.
	if left -= statementMargin; left < time.Millisecond {
		return nil, context.DeadlineExceeded
	}
	// A delete that waits looks at the time once a second, so it would go on to the next full one.
	if left > time.Second {
		left = left.Truncate(time.Second)
	}
	own := limits(left)
	maps.Copy(own, more)
	return clickhouse.Context(ctx, append(options, clickhouse.WithSettings(own))...), nil
}

// lostError is a write whose outcome is unknown: it may still run at the server. It is no answer to the
// caller, who then waits for the deadline.
type lostError struct{ error }

func (e lostError) Unwrap() error { return e.error }

// ended tells a write that is over at the server from one that may still run there.
func ended(err error) error {
	if err == nil {
		return nil
	}
	if _, answered := errors.AsType[*clickhouse.Exception](err); answered {
		return err
	}
	if dial, ok := errors.AsType[*net.OpError](err); ok && dial.Op == "dial" {
		return err
	}
	return lostError{err}
}

// write runs a statement that changes something.
func (s *session) write(ctx context.Context, statement string) error {
	return s.writeWith(ctx, nil, statement)
}

// drop drops tables and views of any size: the server refuses a table past 50 GB otherwise.
func (s *session) drop(ctx context.Context, names ...string) error {
	return s.writeWith(ctx, clickhouse.Settings{"max_table_size_to_drop": 0, "max_partition_size_to_drop": 0}, "DROP TABLE IF EXISTS "+identifiers(names))
}

func (s *session) writeWith(ctx context.Context, more clickhouse.Settings, statement string) error {
	ctx, err := limited(ctx, more)
	if err != nil {
		return err
	}
	return ended(s.conn.Exec(ctx, statement))
}

// read hands each row of an answer to scan.
func (s *session) read(ctx context.Context, statement string, scan func(driver.Rows) error) error {
	return s.readWith(ctx, nil, statement, scan)
}

func (s *session) readWith(ctx context.Context, more clickhouse.Settings, statement string, scan func(driver.Rows) error) error {
	ctx, err := limited(ctx, more)
	if err != nil {
		return err
	}
	rows, err := s.conn.Query(ctx, statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// insert puts rows with these columns into a table in one statement.
func (s *session) insert(ctx context.Context, table string, columns []*v1.WarehouseColumn, rows [][]any) error {
	names, types := make([]string, len(columns)), make([]clickhouse.ColumnNameAndType, len(columns))
	for i, column := range columns {
		names[i], types[i] = column.GetName(), clickhouse.ColumnNameAndType{Name: column.GetName(), Type: columnType(column)}
	}
	// With the types the client does not ask the server for them.
	ctx, err := limited(ctx, nil, clickhouse.WithColumnNamesAndTypes(types))
	if err != nil {
		return err
	}
	batch, err := s.conn.PrepareBatch(ctx, "INSERT INTO "+identifier(table)+" ("+identifiers(names)+")")
	if err != nil {
		// Nothing was sent.
		return err
	}
	for _, row := range rows {
		if err := batch.Append(row...); err != nil {
			return err
		}
	}
	return ended(batch.Send())
}

// The codes are of https://github.com/ClickHouse/ClickHouse/blob/master/src/Common/ErrorCodes.cpp
var kinds = map[int32]v1.IssueKind{
	81:  v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED,      // UNKNOWN_DATABASE
	115: v1.IssueKind_ISSUE_KIND_UNSUPPORTED,         // UNKNOWN_SETTING, from a server too old for one of settings
	164: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,   // READONLY
	452: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,   // SETTING_CONSTRAINT_VIOLATION
	497: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,   // ACCESS_DENIED
	192: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, // UNKNOWN_USER
	193: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, // WRONG_PASSWORD
	194: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, // REQUIRED_PASSWORD
	516: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, // AUTHENTICATION_FAILED
	201: v1.IssueKind_ISSUE_KIND_THROTTLED,           // QUOTA_EXCEEDED
	// Somebody changed a table of the feed, and the same statement fails again.
	6:   v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // CANNOT_PARSE_TEXT
	16:  v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // NO_SUCH_COLUMN_IN_TABLE
	47:  v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // UNKNOWN_IDENTIFIER
	48:  v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // NOT_IMPLEMENTED
	53:  v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // TYPE_MISMATCH
	70:  v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // CANNOT_CONVERT_TYPE
	117: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // INCORRECT_DATA
	344: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, // SUPPORT_IS_DISABLED
}

func wrongSetting(name string) *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: name}
}

// issueOf says what an error means for the member. Its text may hold values of the database, so it goes no
// further.
func issueOf(err error) *v1.Issue {
	if server, ok := errors.AsType[*clickhouse.Exception](err); ok {
		issue := &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, ErrorCode: server.Code}
		if kind, known := kinds[server.Code]; known {
			issue.Kind = kind
		}
		if server.Code == 81 {
			issue.Setting = databaseSetting
		}
		return issue
	}
	if answer, ok := errors.AsType[*clickhouse.HTTPError](err); ok && answer.StatusCode < http.StatusInternalServerError && answer.StatusCode != http.StatusTooManyRequests {
		// Something else than ClickHouse is there.
		return wrongSetting(hostSetting)
	}
	if name, ok := errors.AsType[*net.DNSError](err); ok && name.IsNotFound {
		return wrongSetting(hostSetting)
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return wrongSetting(hostSetting)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok || errors.Is(err, databaseaccess.ErrCertificate) {
		return wrongSetting(certificateSetting)
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		// The server's own certificate is at fault, as one that has expired is. No setting changes that.
		return wrongSetting("")
	}
	if errors.Is(err, http.ErrSchemeMismatch) {
		return wrongSetting(portSetting)
	}
	if slices.ContainsFunc([]error{ssrf.ErrProhibitedIP, ssrf.ErrProhibitedNetwork}, func(prohibited error) bool { return errors.Is(err, prohibited) }) {
		return wrongSetting(hostSetting)
	}
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
}
