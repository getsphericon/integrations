package postgres

import (
	"context"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/jackc/pgx/v5"
)

// place is where a table of the contract stands in the schema.
type place struct {
	// plain is the name readers know, of a view over the rows. What is built on a view stays with it when the view
	// is given another table, and what is built on a table would go on reading that very table under any name.
	plain string
	// rows is the table that holds the rows.
	rows string
	// beside is the table a load anew fills.
	beside string
}

func placeOf(table string) place {
	return place{plain: table, rows: table + "__internal", beside: table + "__new"}
}

func (p place) names() []string { return []string{p.plain, p.rows, p.beside} }

// text is what the comment of the table with the rows says to a person.
func (p place) text() string {
	return "Not for reading: it is replaced when the data is loaded anew. Read " + p.plain + "."
}

// field is a column of a table or a view in the schema.
type field struct{ name, kind string }

func namesOf(columns []field) []string {
	names := make([]string, len(columns))
	for i, column := range columns {
		names[i] = column.name
	}
	return names
}

// lacking are the columns of wanted that have no column of their name.
func lacking(columns, wanted []field) []field {
	names := namesOf(columns)
	return slices.DeleteFunc(slices.Clone(wanted), func(column field) bool { return slices.Contains(names, column.name) })
}

// standing is what has a name in the schema.
type standing struct {
	warehousemark.Mark

	kind    string
	columns []field
	// options are those of a view, each as its name, `=` and its value.
	options []string
	// owned is whether it belongs to the user, and usable whether to them or to a role whose rights they have.
	owned, usable bool
}

// tableOf and viewOf tell whether it is one that the feed made.
func (s standing) tableOf(feed string) bool { return s.Feed == feed && s.View == "" && s.kind == "r" }
func (s standing) viewOf(feed string) bool  { return s.Feed == feed && s.View != "" && s.kind == "v" }

func (t *transaction) schemaStands(ctx context.Context) (there bool, err error) {
	err = t.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_namespace WHERE nspname = $1::text)", string(t.namespace)).Scan(&there)
	return there, err
}

// look finds which of names are taken in the schema, and by what. A type takes a name from the tables too.
//
// It reads the catalog, where every user sees every table. The information_schema shows a user only what they have a
// right to, so that a lost grant would look like a dropped table there, and the caller would send the history again:
// https://www.postgresql.org/docs/current/information-schema.html
func (t *transaction) look(ctx context.Context, names []string) (map[string]standing, error) {
	rows, err := t.Query(ctx, `
		SELECT c.relname::text, c.relkind::text, coalesce(obj_description(c.oid, 'pg_class'), ''),
			array_agg(a.attname::text ORDER BY a.attnum) FILTER (WHERE a.attname IS NOT NULL),
			array_agg(format_type(a.atttypid, a.atttypmod) ORDER BY a.attnum) FILTER (WHERE a.attname IS NOT NULL),
			c.reloptions, pg_get_userbyid(c.relowner) = current_user, pg_has_role(c.relowner, 'USAGE')
		FROM pg_class c LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $1::text) AND c.relname = ANY ($2::text[])
		GROUP BY c.oid
		UNION ALL
		SELECT typname::text, 'type', '', NULL, NULL, NULL, false, false FROM pg_type
		WHERE typnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $1::text) AND typname = ANY ($2::text[]) AND typrelid = 0`, string(t.namespace), names)
	if err != nil {
		return nil, err
	}
	stands := make(map[string]standing, len(names))
	var name, kind, comment string
	var columns, kinds, options []string
	var owned, usable bool
	_, err = pgx.ForEachRow(rows, []any{&name, &kind, &comment, &columns, &kinds, &options, &owned, &usable}, func() error {
		found := standing{Mark: warehousemark.Of(comment), kind: kind, options: options, owned: owned, usable: usable}
		for i := range columns {
			found.columns = append(found.columns, field{columns[i], kinds[i]})
		}
		stands[name] = found
		return nil
	})
	return stands, err
}

// secured tells whether one of the tables has row security. Its policies are not carried over to another table, which
// would show a reader the rows that they keep from them.
func (t *transaction) secured(ctx context.Context, tables ...string) (secured bool, err error) {
	err = t.QueryRow(ctx, `
		SELECT coalesce(bool_or(relrowsecurity), false) FROM pg_class
		WHERE relnamespace = (SELECT oid FROM pg_namespace WHERE nspname = $1::text) AND relname = ANY ($2::text[])`, string(t.namespace), tables).Scan(&secured)
	return secured, err
}

// foreign tells whether one of the names a table needs is taken by what this feed did not make.
func foreign(at place, stands map[string]standing, feed string) bool {
	for _, name := range at.names() {
		found, there := stands[name]
		own := found.tableOf(feed)
		if name == at.plain {
			own = found.viewOf(feed)
		}
		if there && !own {
			return true
		}
	}
	return false
}

// columnsOf has a type for every type of the contract that a table has. No column but the key is declared as never
// empty: a caller may leave one out.
func columnsOf(table *v1.WarehouseTable) []field {
	columns := make([]field, len(table.GetColumns()))
	for i, described := range table.GetColumns() {
		columns[i] = field{described.GetName(), map[v1.WarehouseType]string{
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:      "bigint",
			v1.WarehouseType_WAREHOUSE_TYPE_TEXT:         "text",
			v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:      "boolean",
			v1.WarehouseType_WAREHOUSE_TYPE_TIME:         "timestamptz",
			v1.WarehouseType_WAREHOUSE_TYPE_DATE:         "date",
			v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:      "numeric",
			v1.WarehouseType_WAREHOUSE_TYPE_JSON:         "jsonb",
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST: "bigint[]",
			v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:    "jsonb",
		}[described.GetType()]}
	}
	return columns
}

// createTable makes a table with its indexes. They serve one action over a period, one person's history and a
// removal by Contact. The names of the indexes are the server's choice, which is always a free one.
func (t *transaction) createTable(ctx context.Context, name string, table *v1.WarehouseTable, mark warehousemark.Mark, text string) error {
	definitions := make([]string, 0, len(table.GetColumns())+1)
	for _, column := range columnsOf(table) {
		definitions = append(definitions, identifier(column.name)+" "+column.kind)
	}
	definitions = append(definitions, "PRIMARY KEY ("+identifier(table.GetKeyColumn())+")")
	statements := []string{"CREATE TABLE " + t.name(name) + " (" + strings.Join(definitions, ", ") + ")", t.commentOn("TABLE", name, mark, text)}
	contact, events := table.GetContactColumn(), table.GetName() == eventsTable
	switch {
	case events:
		for _, first := range []string{actionColumn, contact} {
			statements = append(statements, "CREATE INDEX ON "+t.name(name)+" ("+identifier(first)+", "+identifier(timeColumn)+")")
		}
	case contact != "" && contact != table.GetKeyColumn():
		statements = append(statements, "CREATE INDEX ON "+t.name(name)+" ("+identifier(contact)+")")
	}
	return t.runAll(ctx, statements)
}

func (t *transaction) runAll(ctx context.Context, statements []string) error {
	for _, statement := range statements {
		if err := t.run(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// addColumns changes no row: https://www.postgresql.org/docs/current/sql-altertable.html
func (t *transaction) addColumns(ctx context.Context, name string, columns []field) error {
	if len(columns) == 0 {
		return nil
	}
	added := make([]string, len(columns))
	for i, column := range columns {
		added[i] = "ADD COLUMN " + identifier(column.name) + " " + column.kind
	}
	return t.run(ctx, "ALTER TABLE "+t.name(name)+" "+strings.Join(added, ", "))
}

func (t *transaction) drop(ctx context.Context, table string) error {
	return t.run(ctx, "DROP TABLE "+t.name(table))
}

func (t *transaction) commentOn(kind, name string, mark warehousemark.Mark, text string) string {
	return "COMMENT ON " + kind + " " + t.name(name) + " IS " + literal(mark.Comment(text))
}

// shut keeps readers out of a view and the table behind it until the end of the transaction. They come to the view
// first, and a change that began with the table would stop them halfway, each waiting for the other:
// https://www.postgresql.org/docs/current/sql-lock.html
func (t *transaction) shut(ctx context.Context, view string) error {
	return t.run(ctx, "LOCK TABLE "+t.name(view)+" IN ACCESS EXCLUSIVE MODE")
}

// upsert keeps the newer version of a row. The same version again changes the row only where it says something else,
// as it does for a column that the table did not have before. No id may be there twice:
// https://www.postgresql.org/docs/current/sql-insert.html#SQL-ON-CONFLICT
func (t *transaction) upsert(ctx context.Context, into string, table *v1.WarehouseTable, rows []row) error {
	if len(rows) == 0 {
		return nil
	}
	columns := columnsOf(table)
	names, casts, parameters := make([]string, len(columns)), make([]string, len(columns)), make([]string, len(columns))
	aliases, sets := make([]string, len(columns)), make([]string, len(columns))
	held, given := make([]string, len(columns)), make([]string, len(columns))
	arguments := make([]any, len(columns))
	for i, column := range columns {
		number := integer(int64(i + 1))
		names[i], aliases[i] = identifier(column.name), "c"+number
		casts[i], parameters[i] = "given.c"+number+"::"+column.kind, "$"+number+"::text[]"
		held[i], given[i] = "held."+names[i], "excluded."+names[i]
		sets[i] = names[i] + " = " + given[i]
		values := make([]*string, len(rows))
		for j, row := range rows {
			values[j] = row.values[i]
		}
		arguments[i] = values
	}
	list := func(items []string) string { return strings.Join(items, ", ") }
	version := identifier(table.GetVersionColumn())
	return t.run(ctx, "INSERT INTO "+t.name(into)+" AS held ("+list(names)+") SELECT "+list(casts)+" FROM unnest("+list(parameters)+") AS given ("+list(aliases)+
		") ON CONFLICT ("+identifier(table.GetKeyColumn())+") DO UPDATE SET "+list(sets)+
		" WHERE held."+version+" <= excluded."+version+" AND ("+list(held)+") IS DISTINCT FROM ("+list(given)+")", arguments...)
}

// remove takes out the rows whose column has one of these ids.
func (t *transaction) remove(ctx context.Context, from, column string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return t.run(ctx, "DELETE FROM "+t.name(from)+" WHERE "+identifier(column)+" = ANY ($1::bigint[])", ids)
}

// grants are the statements that give everybody but the owner the rights on to that they have on of. One on a
// single column needs the column.
func (t *transaction) grants(ctx context.Context, of, to string, columns []string) ([]string, error) {
	var grants []string
	err := t.QueryRow(ctx, `
		SELECT coalesce(array_agg(format('GRANT %s%s ON %s TO %s%s', privilege_type, ' (' || quote_ident(held.name) || ')', $2::text,
			CASE grantee WHEN 0 THEN 'PUBLIC' ELSE grantee::regrole::text END, CASE WHEN is_grantable THEN ' WITH GRANT OPTION' END)), '{}')
		FROM (
			SELECT NULL::text AS name, relacl AS acl, relowner FROM pg_class WHERE oid = $1::regclass
			UNION ALL
			SELECT attname, attacl, relowner FROM pg_attribute JOIN pg_class ON pg_class.oid = attrelid
			WHERE attrelid = $1::regclass AND attname = ANY ($3::text[]) AND NOT attisdropped
		) AS held, aclexplode(held.acl) WHERE grantee <> relowner`, t.name(of), t.name(to), columns).Scan(&grants)
	return grants, err
}

// grantOnly takes away what the default privileges gave to a new table or view, and gives these rights.
func (t *transaction) grantOnly(ctx context.Context, name string, grants []string) error {
	var revokes []string
	if err := t.QueryRow(ctx, `
		SELECT coalesce(array_agg(DISTINCT format('REVOKE ALL ON %s FROM %s', $1::text, CASE grantee WHEN 0 THEN 'PUBLIC' ELSE grantee::regrole::text END)), '{}')
		FROM pg_class, aclexplode(relacl) WHERE oid = $1::regclass AND grantee <> relowner`, t.name(name)).Scan(&revokes); err != nil {
		return err
	}
	return t.runAll(ctx, append(revokes, grants...))
}
