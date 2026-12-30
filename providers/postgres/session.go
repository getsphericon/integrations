package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// A statement ends at least this long before its call.
	statementMargin = 250 * time.Millisecond
	// A change of a table or a view waits for its readers, and every later reader waits behind it, a report of an
	// hour included. So it waits this long at first and twice as long each time, up to the longest wait, and lets
	// readers pass between two tries for pausesPerWait times as long.
	firstLockWait = time.Second
	longestWait   = 8 * time.Second
	pausesPerWait = 4
	// What keeps readers out ends this long after the server last heard of its call. The network can go away
	// without a word, and they would wait until the call has to end.
	longestSilence = 5 * time.Second
)

// namespace is the schema of a feed.
type namespace string

// name is that of a table or a view in it, as a statement has it.
func (n namespace) name(name string) string { return pgx.Identifier{string(n), name}.Sanitize() }

// The settings of a transaction. Each has effect until the transaction ends, so that a connection pooler can give
// the session to somebody else, and replaces a value the user or the database may have. A server that does not
// know one leaves it out: transaction_timeout came with version 17.
//
// They go in one message with the BEGIN. The network could go away between two, and the server would keep the
// transaction for as long as it has the connection.
const beginWith = `BEGIN ISOLATION LEVEL READ COMMITTED; SELECT pg_catalog.set_config(known.name, wanted.value, true)
	FROM (VALUES %s) AS wanted (name, value) JOIN pg_catalog.pg_settings AS known ON known.name = wanted.name
	WHERE known.name <> 'synchronous_commit' OR known.setting = 'off'`

// session speaks to the schema of one feed.
type session struct {
	namespace

	conn *pgx.Conn
}

func (a *Adapter) openFeed(ctx context.Context, to account) (*session, error) {
	conn, err := a.connect(ctx, to, "warehouse feed")
	if err != nil {
		return nil, err
	}
	return &session{conn: conn, namespace: namespace(to.schema)}, nil
}

func (s *session) close(ctx context.Context) { _ = s.conn.Close(ctx) }

// transaction is one of the statements of a feed.
type transaction struct {
	pgx.Tx
	namespace
}

type transactionOptions struct {
	// table names the table of the contract that the transaction changes. Two about one table follow each other.
	table string
	// lockWait is how long a statement waits for a lock, and as long as its call lasts when it is zero.
	lockWait time.Duration
	// brief is for work that waits for nothing of the caller's.
	brief bool
	// undone has the work rolled back at its end.
	undone bool
}

// transact does work in one transaction, so that all of it is there in the end or nothing.
//
// It holds a lock of the table's name from its start to its end. A statement of a call that was lost may still run,
// or its COMMIT may still come: this transaction waits for the end of that one, and so nothing of it is written after
// what this one does. A lock of the table itself would end each autovacuum of it:
// https://www.postgresql.org/docs/current/routine-vacuuming.html#AUTOVACUUM
func (s *session) transact(ctx context.Context, options transactionOptions, work func(*transaction) error) error {
	left, err := timeLeft(ctx)
	if err != nil {
		return err
	}
	silence := left + statementMargin
	if options.brief {
		silence = min(silence, longestSilence)
	}
	settings := map[string]string{
		// They end what a lost call left at the server. The transaction's own is the last to come, since it ends the
		// session where the others end a statement.
		"statement_timeout": milliseconds(left), "idle_in_transaction_session_timeout": milliseconds(silence),
		"transaction_timeout": milliseconds(left + statementMargin), "lock_timeout": milliseconds(options.lockWait),
		// An answered COMMIT is on the disk.
		"synchronous_commit": "on",
		// Names mean what the server has for them, and a text what is written.
		"search_path": "pg_catalog", "standard_conforming_strings": "on", "client_encoding": "UTF8", "TimeZone": "UTC", "DateStyle": "ISO",
	}
	values := make([]string, 0, len(settings))
	for name, value := range settings {
		values = append(values, "("+literal(name)+", "+literal(value)+")")
	}
	// The other levels of isolation would fail a transaction whose rows another one changed, and a user may have one
	// by default.
	began, err := s.conn.BeginTx(ctx, pgx.TxOptions{BeginQuery: fmt.Sprintf(beginWith, strings.Join(values, ", "))})
	if err != nil {
		return err
	}
	tx := &transaction{Tx: began, namespace: s.namespace}
	err = tx.run(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "warehouse-feed "+string(s.namespace)+"."+options.table)
	if err == nil {
		err = work(tx)
	}
	if err != nil || options.undone {
		return errors.Join(err, began.Rollback(ctx))
	}
	return ended(began.Commit(ctx))
}

// change is transact for work that takes a lock which readers wait for.
func (s *session) change(ctx context.Context, table string, work func(*transaction) error) error {
	for wait := firstLockWait; ; wait = min(2*wait, longestWait) {
		err := s.transact(ctx, transactionOptions{table: table, lockWait: wait, brief: true}, work)
		if codeOf(err) != lockNotAvailable {
			return err
		}
		pause := pausesPerWait * wait
		if left, over := timeLeft(ctx); over != nil || left < pause+wait {
			return err
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// run runs a statement that ends at the server by the deadline of ctx, also when the connection is lost. The limit
// goes with the statement in one message, as statement_timeout counts from the start of each.
func (t *transaction) run(ctx context.Context, statement string, arguments ...any) error {
	left, err := timeLeft(ctx)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	batch.Queue("SELECT pg_catalog.set_config('statement_timeout', $1, true)", milliseconds(left))
	batch.Queue(statement, arguments...)
	return t.SendBatch(ctx, batch).Close()
}

// attempt runs work and undoes it alone when it fails.
func (t *transaction) attempt(ctx context.Context, work func(*transaction) error) error {
	point, err := t.Begin(ctx)
	if err != nil {
		return err
	}
	if err := work(&transaction{Tx: point, namespace: t.namespace}); err != nil {
		return errors.Join(err, point.Rollback(ctx))
	}
	return point.Commit(ctx)
}

func identifier(name string) string { return pgx.Identifier{name}.Sanitize() }

// literal is for the statements that take no parameters.
func literal(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

func timeLeft(ctx context.Context) (time.Duration, error) {
	deadline, _ := ctx.Deadline()
	// The server takes 0 for no limit at all.
	left := time.Until(deadline) - statementMargin
	if left < time.Millisecond {
		return 0, context.DeadlineExceeded
	}
	return left, nil
}

func milliseconds(duration time.Duration) string {
	return strconv.FormatInt(duration.Milliseconds(), 10)
}

// lostError is a COMMIT whose outcome is unknown.
type lostError struct{ error }

func (e lostError) Unwrap() error { return e.error }

// ended tells a COMMIT that the server refused from one that it may have carried out: what ends a session can come
// after the COMMIT was written to the disk.
func ended(err error) error {
	if server, ok := errors.AsType[*pgconn.PgError](err); err == nil || ok && server.SeverityUnlocalized == "ERROR" {
		return err
	}
	return lostError{err}
}

// The codes are of https://www.postgresql.org/docs/current/errcodes-appendix.html
const (
	lockNotAvailable      = "55P03"
	insufficientPrivilege = "42501"
	invalidDefinition     = "42P16"
	dependentObjects      = "2BP01"
	undefinedTable        = "42P01"
	undefinedSchema       = "3F000"
	readOnly              = "25006"
)

func codeOf(err error) string {
	if server, ok := errors.AsType[*pgconn.PgError](err); ok {
		return server.Code
	}
	return ""
}

func wrongSetting(name string) *v1.Issue {
	return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, Setting: name}
}

// feedIssueOf says what an error of a feed's statement means for the member. Its text may hold values of the
// database, so it goes no further.
func feedIssueOf(err error) *v1.Issue {
	code := codeOf(err)
	switch {
	case code == undefinedSchema:
		return wrongSetting(schemaSetting)
	// Something of the customer's holds on to a table that is not for reading.
	case code == dependentObjects:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}
	// The server takes no writes now, as in a failover, which passes by itself: the check tells one that never
	// will. Or somebody dropped the table under the call, which the next one finds out.
	case code == readOnly, code == undefinedTable:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	case code == insufficientPrivilege:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	// Somebody changed a table of the feed, and the same statement fails again: its columns, a value, a constraint
	// or a limit of the server.
	case strings.HasPrefix(code, "42"), strings.HasPrefix(code, "22"), strings.HasPrefix(code, "23"), strings.HasPrefix(code, "54"):
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED}
	}
	return issueOf(err)
}
