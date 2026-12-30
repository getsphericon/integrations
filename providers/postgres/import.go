package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	pageRows = 200
	// A page ends early at this size, well under the contract's 2 MiB.
	maxPageSize = 1 << 20
	// A longer value is left out.
	maxValue   = 1000
	maxColumns = 50
	// The largest whole number that a property holds exactly.
	maxWhole = 1<<53 - 1
)

// errTable says that the table or its columns are not as the setup asks.
var errTable = errors.New("the table cannot be read as people")

// customColumn is a name the caller takes as a property's.
var customColumn = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)

// The columns with a meaning. An ORM's spelling of a name is read too.
var (
	idColumn             = []string{"id"}
	emailColumn          = []string{"email"}
	phoneColumn          = []string{"phone"}
	firstNameColumn      = []string{"first_name", "firstName"}
	lastNameColumn       = []string{"last_name", "lastName"}
	localeColumn         = []string{"locale"}
	updatedColumn        = []string{"updated_at", "updatedAt"}
	subscriptionColumn   = []string{"email_subscription", "emailSubscription"}
	subscriptionAtColumn = []string{"email_subscription_at", "emailSubscriptionAt"}
)

type kind int

const (
	other kind = iota
	text
	number
	boolean
	date
	instant // A time with a zone, or one without that is read as UTC.
)

type column struct {
	name string
	kind kind
	// The name of its type, to compare a value of the checkpoint with.
	typeName string
	// The type has one order and equality, so that rows can be paged by it.
	sortable bool
}

type table struct {
	name    pgx.Identifier
	columns map[string]column
}

func (t table) find(names []string) (column, bool) {
	for _, name := range names {
		if found, ok := t.columns[name]; ok {
			return found, true
		}
	}
	return column{}, false
}

// ReadImportPage reads the people of a table in the order of their ids. A period reads those whose
// updated_at lies in it.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	to, ok := a.accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok {
		return issue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	if req.GetAccount().GetId() != to.id() {
		return issue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}), nil
	}
	from, until, ok := period(req.GetWindow())
	if !ok || req.GetStreamId() != customersStream {
		return issue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}
	further, ok := furtherColumns(req.GetParameters()[columnsParameter])
	if !ok {
		return issue(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	var page *v1.ReadImportPageResponse
	err := a.read(ctx, to, func(ctx context.Context, tx pgx.Tx) error {
		source, err := describe(ctx, tx, req.GetParameters()[tableParameter])
		if err != nil {
			return err
		}
		page, err = readPeople(ctx, tx, source, further, string(req.GetCheckpoint()), from, until)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return issue(issueOf(err)), nil
	}
	return page, nil
}

func issue(issue *v1.Issue) *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: issue}
}

// period is the bounds of a read of changes, both empty when it reads everyone.
func period(window *v1.ImportReadWindow) (from, until string, ok bool) {
	from, until = window.GetUpdatedFrom(), window.GetUpdatedUntil()
	for _, bound := range []string{from, until} {
		if bound == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, bound); err != nil {
			return "", "", false
		}
	}
	return from, until, true
}

func furtherColumns(typed string) ([]string, bool) {
	var names []string
	for name := range strings.SplitSeq(typed, ",") {
		if name = strings.TrimSpace(name); name == "" || slices.Contains(names, name) {
			continue
		}
		if !customColumn.MatchString(name) {
			return nil, false
		}
		names = append(names, name)
	}
	return names, len(names) <= maxColumns
}

// describe finds a table or a view by the name typed and reads its columns. A domain counts as the
// type it is made of. A materialized view is none of them: its rows appear when it is refreshed, with an
// updated_at whose period has been read.
func describe(ctx context.Context, tx pgx.Tx, typed string) (table, error) {
	schema, name, qualified := strings.Cut(strings.TrimSpace(typed), ".")
	if !qualified {
		schema, name = "", schema
	}
	rows, err := tx.Query(ctx, `
		SELECT n.nspname::text, a.attname::text, b.typname::text, b.typcategory::text, format_type(b.oid, NULL),
			b.typnamespace = 'pg_catalog'::regnamespace
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		CROSS JOIN LATERAL (
			WITH RECURSIVE made AS (
				SELECT t.oid, t.typtype, t.typbasetype FROM pg_catalog.pg_type t WHERE t.oid = a.atttypid
				UNION ALL
				SELECT t.oid, t.typtype, t.typbasetype FROM made JOIN pg_catalog.pg_type t ON made.typtype = 'd' AND t.oid = made.typbasetype
			)
			SELECT oid FROM made WHERE typtype <> 'd'
		) base
		JOIN pg_catalog.pg_type b ON b.oid = base.oid
		WHERE c.relkind IN ('r', 'p', 'v', 'f') AND c.relname::text = $1::text
			AND CASE WHEN $2::text = '' THEN pg_catalog.pg_table_is_visible(c.oid) ELSE n.nspname::text = $2::text END
		LIMIT 2000`, name, schema)
	if err != nil {
		return table{}, err
	}
	out := table{columns: make(map[string]column)}
	var owner, columnName, typeName, category, formatted string
	var builtIn bool
	_, err = pgx.ForEachRow(rows, []any{&owner, &columnName, &typeName, &category, &formatted, &builtIn}, func() error {
		out.name = pgx.Identifier{owner, name}
		out.columns[columnName] = columnOf(columnName, typeName, category, formatted, builtIn)
		return nil
	})
	if err != nil {
		return table{}, err
	}
	if len(out.columns) == 0 {
		return table{}, errTable
	}
	return out, nil
}

func columnOf(name, typeName, category, formatted string, builtIn bool) column {
	out := column{name: name, typeName: formatted}
	switch {
	case !builtIn:
		// An extension's text, such as citext, can compare in one way and be sorted in another when its
		// schema is not in the search path, so rows are not paged by it.
		if category == "S" || category == "E" {
			out.kind = text
		}
	case typeName == "uuid":
		out.kind, out.sortable = text, true
	case typeName == "bpchar":
		out.kind = text
	case category == "S":
		out.kind, out.sortable = text, true
	case slices.Contains([]string{"int2", "int4", "int8", "numeric"}, typeName):
		out.kind, out.sortable = number, true
	case typeName == "float4", typeName == "float8":
		out.kind = number
	case typeName == "bool":
		out.kind = boolean
	case typeName == "date":
		out.kind = date
	case typeName == "timestamp", typeName == "timestamptz":
		out.kind = instant
	}
	return out
}

// selected is an expression of the column as text, null when the value is too long.
func (c column) selected() string {
	name := "t." + pgx.Identifier{c.name}.Sanitize()
	switch c.kind {
	case instant:
		// The session's zone is UTC, which a time without a zone is taken to be in.
		return `to_char(` + name + `::timestamptz, 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`
	case text:
		return fmt.Sprintf("CASE WHEN length(%[1]s::text) <= %[2]d THEN %[1]s::text END", name, maxValue)
	default:
		return name + "::text"
	}
}

func readPeople(ctx context.Context, tx pgx.Tx, source table, further []string, after, from, until string) (*v1.ReadImportPageResponse, error) {
	id, hasID := source.find(idColumn)
	updated, hasUpdated := source.find(updatedColumn)
	if !hasID || !id.sortable || !hasUpdated || updated.kind != instant {
		return nil, errTable
	}
	// The id is read whole: a long one is refused below and not cut.
	fields := []string{"t." + pgx.Identifier{id.name}.Sanitize() + "::text"}
	columns := []column{id}
	place := func(names []string, wanted kind) (int, error) {
		found, ok := source.find(names)
		if !ok {
			return -1, nil
		}
		if found.kind != wanted {
			return 0, errTable
		}
		expression := found.selected()
		if &names[0] == &subscriptionColumn[0] {
			// A long value is an unknown answer, and must not look like none.
			expression = fmt.Sprintf("left(%s::text, %d)", "t."+pgx.Identifier{found.name}.Sanitize(), maxValue)
		}
		fields, columns = append(fields, expression), append(columns, found)
		return len(fields) - 1, nil
	}
	var known struct{ email, phone, firstName, lastName, locale, subscription, subscriptionAt int }
	for _, column := range []struct {
		names []string
		kind  kind
		index *int
	}{
		{emailColumn, text, &known.email}, {phoneColumn, text, &known.phone}, {firstNameColumn, text, &known.firstName},
		{lastNameColumn, text, &known.lastName}, {localeColumn, text, &known.locale},
		{subscriptionColumn, text, &known.subscription}, {subscriptionAtColumn, instant, &known.subscriptionAt},
	} {
		index, err := place(column.names, column.kind)
		if err != nil {
			return nil, err
		}
		*column.index = index
	}
	if known.email < 0 && known.phone < 0 {
		return nil, errTable
	}
	firstFurther := len(fields)
	for _, name := range further {
		found, ok := source.columns[name]
		if !ok || found.kind == other {
			return nil, errTable
		}
		fields, columns = append(fields, found.selected()), append(columns, found)
	}

	// The columns are named through the table: a bare name in ORDER BY would be the text selected.
	idName, updatedName := "t."+pgx.Identifier{id.name}.Sanitize(), "t."+pgx.Identifier{updated.name}.Sanitize()
	conditions := []string{idName + " IS NOT NULL"}
	var arguments []any
	where := func(condition, value string) {
		if value != "" {
			arguments = append(arguments, value)
			conditions = append(conditions, fmt.Sprintf(condition, len(arguments)))
		}
	}
	where(idName+" > $%d::"+id.typeName, after)
	// The bound is turned to the column's type and not the column to the bound's, which no index serves.
	bound := "$%d::timestamptz"
	if updated.typeName != "timestamp with time zone" {
		bound += " AT TIME ZONE 'UTC'"
	}
	where(updatedName+" >= "+bound, from)
	where(updatedName+" < "+bound, until)
	rows, err := tx.Query(ctx, "SELECT "+strings.Join(fields, ", ")+" FROM "+source.name.Sanitize()+" t WHERE "+
		strings.Join(conditions, " AND ")+" ORDER BY "+idName+" LIMIT "+strconv.Itoa(pageRows+1), arguments...)
	if err != nil {
		return nil, err
	}
	values := make([]*string, len(fields))
	targets := make([]any, len(fields))
	for i := range values {
		targets[i] = &values[i]
	}
	at := func(index int) string {
		if index < 0 || values[index] == nil || !utf8.ValidString(*values[index]) {
			return ""
		}
		return strings.TrimSpace(*values[index])
	}

	page := &v1.ReadImportPageResponse{Complete: true}
	size, last := 0, after
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		current := cmp.Or(values[0], new(string))
		// Two rows of one id would be one person, and a page could end between them.
		if sameID(id.kind, *current, last) || len(*current) > maxValue || !utf8.ValidString(*current) {
			return nil, errTable
		}
		if len(page.GetOperations()) == pageRows || size > maxPageSize {
			page.Complete, page.Checkpoint = false, []byte(last)
			break
		}
		last = *current
		operation := &v1.ImportOperation{}
		subscription, ok := subscriptionOf(at(known.subscription), at(known.subscriptionAt))
		if ok {
			operation.Effect = &v1.ImportOperation_Customer{Customer: &v1.Customer{
				ExternalId: last, Email: at(known.email), Phone: phonenumber.Pick(at(known.phone)),
				FirstName: at(known.firstName), LastName: at(known.lastName), Locale: at(known.locale),
				EmailSubscription: subscription, Properties: propertiesOf(columns[firstFurther:], values[firstFurther:]),
			}}
		} else {
			operation.Effect = &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: last, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}
		}
		read := 0
		for _, value := range values {
			read += len(*cmp.Or(value, new(string)))
		}
		size += max(read, proto.Size(operation))
		page.Operations = append(page.Operations, operation)
	}
	// Rows left unread go with the connection.
	if !page.GetComplete() {
		return page, nil
	}
	return page, rows.Err()
}

// sameID tells whether two ids are equal to the database, for which 1.0 and 1.00 are one number.
func sameID(kind kind, a, b string) bool {
	if kind == number {
		a, b = wholeOf(a), wholeOf(b)
	}
	return a == b
}

func wholeOf(number string) string {
	if !strings.Contains(number, ".") {
		return number
	}
	return strings.TrimRight(strings.TrimRight(number, "0"), ".")
}

// subscriptionOf reads the person's answer. A value that is neither word may be a refusal, so the
// person is not taken without it.
func subscriptionOf(state, at string) (*v1.EmailSubscription, bool) {
	out := &v1.EmailSubscription{}
	switch strings.ToLower(state) {
	case "":
		return nil, true
	case "subscribed":
		out.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED
	case "unsubscribed":
		out.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED
	default:
		return nil, false
	}
	if recorded, err := time.Parse(time.RFC3339Nano, at); err == nil {
		out.RecordedAt = timestamppb.New(recorded)
	}
	return out, true
}

func propertiesOf(columns []column, values []*string) map[string]*structpb.Value {
	properties := make(map[string]*structpb.Value, len(columns))
	for i, column := range columns {
		if values[i] == nil || !utf8.ValidString(*values[i]) {
			continue
		}
		raw := *values[i]
		var value *structpb.Value
		switch column.kind {
		case number:
			parsed, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
				continue
			}
			// A whole number this large is mostly an id, and would be told as another one.
			if math.Abs(parsed) > maxWhole && !strings.HasPrefix(column.typeName, "double") && column.typeName != "real" {
				continue
			}
			value = structpb.NewNumberValue(parsed)
		case boolean:
			value = structpb.NewBoolValue(raw == "true")
		default:
			if raw == "" {
				continue
			}
			value = structpb.NewStringValue(raw)
		}
		properties["custom."+column.name] = value
	}
	return properties
}
