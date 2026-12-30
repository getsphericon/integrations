package clickhouse

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// eventsTable is the one table that is read as it is. It is the largest, FINAL would slow each query of it, and
// a customer's own materialized view follows its inserts.
const eventsTable = "events"

// place is where a table of the contract stands in the database.
type place struct {
	// plain is the name readers know.
	plain string
	// rows is the table that holds the rows: the plain name is a view over it, except for the Events.
	rows string
	// beside is the table a load anew fills.
	beside string
	// old is where the replaced table waits to be dropped.
	old string
}

func placeOf(table string) place {
	at := place{plain: table, rows: table + "__internal", beside: table + "__new", old: table + "__old"}
	if table == eventsTable {
		at.rows = table
	}
	return at
}

// paired tells whether readers have a view in front of the rows.
func (p place) paired() bool { return p.rows != p.plain }

func (p place) names() []string { return slices.Compact([]string{p.plain, p.rows, p.beside, p.old}) }

// text is what the comment of the table with the rows says to a person.
func (p place) text() string {
	if p.paired() {
		return "Not for reading: it can hold older versions of a row. Read " + p.plain + "."
	}
	return "What people did, one row for each event."
}

// mark is what the adapter keeps in the comment of each table and view it makes.
type mark struct {
	feed string
	// reload is the load anew that made the table, empty for one that was made in place.
	reload string
	// full is set once the last part of that load is in.
	full bool
	// view is the digest of a view's description, empty for a table.
	view string
}

var markText = regexp.MustCompile(`\[warehouse-feed feed=([A-Za-z0-9_-]{1,64})(?: reload=([A-Za-z0-9_-]{1,64})( full)?)?(?: view=([0-9a-f]+))?\]$`)

func (m mark) comment(text string) string {
	written := text + " Keep this comment, the feed knows its own by it. [warehouse-feed feed=" + m.feed
	if m.reload != "" {
		written += " reload=" + m.reload
		if m.full {
			written += " full"
		}
	}
	if m.view != "" {
		written += " view=" + m.view
	}
	return written + "]"
}

// markOf reads a comment. One without a mark has no feed.
func markOf(comment string) mark {
	found := markText.FindStringSubmatch(comment)
	if found == nil {
		return mark{}
	}
	return mark{feed: found[1], reload: found[2], full: found[3] != "", view: found[4]}
}

// standing is a table or a view that stands in the database.
type standing struct {
	mark
	columns []string
	isView  bool
}

// tableOf and viewOf tell whether it is one that the feed made. A table made `AS` one of the feed has its
// comment too, so the kind has to fit as well.
func (s standing) tableOf(feed string) bool { return s.feed == feed && s.view == "" && !s.isView }
func (s standing) viewOf(feed string) bool  { return s.feed == feed && s.view != "" && s.isView }

// look finds which of names stand in the database, and what they are.
func (s *session) look(ctx context.Context, names []string) (map[string]standing, error) {
	stands := make(map[string]standing, len(names))
	list := literals(names)
	err := s.read(ctx, `SELECT t.name, t.engine, t.comment, c.names FROM system.tables AS t LEFT JOIN (
			SELECT table, arrayMap(c -> c.2, arraySort(groupArray((position, name)))) AS names FROM system.columns
			WHERE database = currentDatabase() AND table IN (`+list+`) GROUP BY table
		) AS c ON c.table = t.name WHERE t.database = currentDatabase() AND t.name IN (`+list+`)`,
		func(row driver.Rows) error {
			var name, engine, comment string
			var columns []string
			if err := row.Scan(&name, &engine, &comment, &columns); err != nil {
				return err
			}
			stands[name] = standing{mark: markOf(comment), columns: columns, isView: engine == "View"}
			return nil
		})
	return stands, err
}

// columnType has a type for every type of the contract that a table has.
func columnType(column *v1.WarehouseColumn) string {
	kind := map[v1.WarehouseType]string{
		v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:      "Int64",
		v1.WarehouseType_WAREHOUSE_TYPE_TEXT:         "String",
		v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:      "Bool",
		v1.WarehouseType_WAREHOUSE_TYPE_TIME:         "DateTime64(6, 'UTC')",
		v1.WarehouseType_WAREHOUSE_TYPE_DATE:         "Date32",
		v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:      "Decimal(38, 9)",
		v1.WarehouseType_WAREHOUSE_TYPE_JSON:         "JSON",
		v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST: "Array(Int64)",
		v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:    "Array(JSON)",
	}[column.GetType()]
	if column.GetNullable() {
		return "Nullable(" + kind + ")"
	}
	return kind
}

// createTable is not partitioned: ReplacingMergeTree merges the versions of a row within a partition only.
func createTable(name string, table *v1.WarehouseTable, comment string) string {
	definitions := make([]string, len(table.GetColumns()))
	for i, column := range table.GetColumns() {
		definitions[i] = identifier(column.GetName()) + " " + columnType(column)
	}
	order := identifier(table.GetKeyColumn())
	if table.GetName() == eventsTable {
		// The versions of an Event share these four: only the others of its columns ever change.
		order = "(action, toDate(occurred_at), occurred_at, id)"
		definitions = append(definitions, "INDEX by_contact contact_id TYPE bloom_filter")
	}
	return "CREATE TABLE " + identifier(name) + " (" + strings.Join(definitions, ", ") + ") ENGINE = ReplacingMergeTree(" +
		identifier(table.GetVersionColumn()) + ") ORDER BY " + order + " COMMENT " + literal(comment)
}

func addColumns(name string, columns []*v1.WarehouseColumn) string {
	added := make([]string, len(columns))
	for i, column := range columns {
		added[i] = "ADD COLUMN IF NOT EXISTS " + identifier(column.GetName()) + " " + columnType(column)
	}
	return "ALTER TABLE " + identifier(name) + " " + strings.Join(added, ", ")
}

// exchange is atomic, and what reads a table by its name reads the other one from then on:
// https://clickhouse.com/docs/reference/statements/exchange
func exchange(one, other string) string {
	return "EXCHANGE TABLES " + identifier(one) + " AND " + identifier(other)
}

func rename(from, to string) string {
	return "RENAME TABLE " + identifier(from) + " TO " + identifier(to)
}

func identifier(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

func identifiers(names []string) string { return joined(names, identifier) }

func literal(text string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(text) + "'"
}

func literals(texts []string) string { return joined(texts, literal) }

func integers(numbers []int64) string {
	return joined(numbers, func(number int64) string { return strconv.FormatInt(number, 10) })
}

func joined[Item any](items []Item, write func(Item) string) string {
	written := make([]string, len(items))
	for i, item := range items {
		written[i] = write(item)
	}
	return strings.Join(written, ", ")
}
