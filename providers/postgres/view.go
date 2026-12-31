package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/getsphericon/integrations/warehouse"
)

const (
	eventsTable  = "events"
	actionColumn = "action"
	timeColumn   = "occurred_at"
)

// view is one the adapter makes.
type view struct {
	name    string
	columns []viewColumn
	// over is the table or the view that it reads, joined what it is joined to, and where the condition on its rows.
	over, joined, where string
	// text is what its comment says to a person.
	text string
}

type viewColumn struct{ name, value string }

// query has first the columns named by present, in their order: PostgreSQL adds a column to a view at its end only.
func (v view) query(present []string) string {
	place := func(column viewColumn) int {
		if at := slices.Index(present, column.name); at >= 0 {
			return at
		}
		return len(present)
	}
	columns := slices.SortedStableFunc(slices.Values(v.columns), func(a, b viewColumn) int { return place(a) - place(b) })
	written := make([]string, len(columns))
	for i, column := range columns {
		written[i] = column.value + " AS " + identifier(column.name)
	}
	return "SELECT " + strings.Join(written, ", ") + " FROM " + v.over + v.joined + v.where
}

// digest tells a description from another. It has nothing of the table, which a load anew replaces.
func (v view) digest() string {
	v.over = ""
	return warehousemark.Digest(v.query(nil))
}

// make makes the view, or gives the present one these columns.
//
// PostgreSQL replaces a view in place only if it keeps every column with its type. Another change takes a new view,
// with the rights and the options of the old one. It refuses that while a view of somebody else's reads the old one, which then stays
// as it is: the customer's view goes on, and a later load changes this one once nothing reads it.
func (t *transaction) make(ctx context.Context, made view, feed string, present standing) error {
	create := "VIEW " + t.name(made.name) + optionsOf(present) + " AS " + made.query(namesOf(present.columns))
	comment := t.commentOn("VIEW", made.name, warehousemark.Mark{Feed: feed, View: made.digest()}, made.text)
	err := t.attempt(ctx, func(t *transaction) error { return t.runAll(ctx, []string{"CREATE OR REPLACE " + create, comment}) })
	if codeOf(err) != invalidDefinition {
		return err
	}
	columns := make([]string, len(made.columns))
	for i, column := range made.columns {
		columns[i] = column.name
	}
	err = t.attempt(ctx, func(t *transaction) error {
		grants, err := t.grants(ctx, made.name, made.name, columns)
		if err != nil {
			return err
		}
		if err := t.runAll(ctx, []string{"DROP VIEW " + t.name(made.name), "CREATE " + create, comment}); err != nil {
			return err
		}
		return t.grantOnly(ctx, made.name, grants)
	})
	if codeOf(err) == dependentObjects {
		return nil
	}
	return err
}

// optionsOf are the options of a view for the statement that replaces it, which would clear them: with whose
// rights it reads, and whether a reader's function sees rows that it leaves out.
func optionsOf(present standing) string {
	if len(present.options) == 0 {
		return ""
	}
	options := make([]string, len(present.options))
	for i, option := range present.options {
		name, value, _ := strings.Cut(option, "=")
		options[i] = identifier(name) + " = " + literal(value)
	}
	return " WITH (" + strings.Join(options, ", ") + ")"
}

// plainView is what readers have in front of the rows of a table.
func (n namespace) plainView(at place, over string, columns []field) view {
	made := view{name: at.plain, over: n.name(over), text: "One row for each " + strings.ReplaceAll(strings.TrimSuffix(at.plain, "s"), "_", " ") + "."}
	for _, column := range columns {
		made.columns = append(made.columns, viewColumn{column.name, identifier(column.name)})
	}
	return made
}

// viewOver is a view of the contract over the view of a table that readers know.
func (n namespace) viewOver(table string, described *v1.WarehouseView) view {
	if described.GetSubject() != nil {
		return n.subjectView(table, described)
	}
	return n.eventView(table, described)
}

// subjectView joins each row that has a name alone to the one id that the table gives with the name. The names are
// read of the whole table: a condition on the view narrows the rows and not them.
func (n namespace) subjectView(table string, described *v1.WarehouseView) view {
	subject := described.GetSubject()
	id, name := identifier(subject.GetIdColumn()), identifier(subject.GetNameColumn())
	made := view{
		name: described.GetName(), text: "The rows of " + table + ", each with what it is about.",
		over: n.name(table) + " AS r",
		joined: " LEFT JOIN (SELECT " + name + " AS name, min(" + id + ") AS id FROM " + n.name(table) +
			" WHERE " + id + " IS NOT NULL GROUP BY " + name + " HAVING min(" + id + ") = max(" + id + ")) AS named ON r." + id + " IS NULL AND named.name = r." + name,
	}
	for _, column := range described.GetColumns() {
		made.columns = append(made.columns, viewColumn{column, "r." + identifier(column)})
	}
	made.columns = append(made.columns,
		viewColumn{subject.GetName(), "coalesce(r." + id + ", named.id, r." + name + ")"},
		viewColumn{subject.GetKnownById(), "(r." + id + " IS NOT NULL OR named.id IS NOT NULL)"})
	return made
}

// eventView shows the Events of one action. It reads the view of the Events, and so follows it to a new table.
func (n namespace) eventView(events string, described *v1.WarehouseView) view {
	made := view{name: described.GetName(), over: n.name(events) + " AS e", text: "The events of one action, with their properties as columns."}
	for _, column := range described.GetColumns() {
		made.columns = append(made.columns, viewColumn{column, "e." + identifier(column)})
	}
	for _, property := range described.GetProperties() {
		value := propertyValue(property)
		if property.GetWithoutPlaceholder() {
			value = "CASE WHEN " + value + " !~ " + literal(warehouse.Placeholder) + " THEN " + value + " END"
		}
		made.columns = append(made.columns, viewColumn{property.GetName(), value})
	}
	made.where = " WHERE e." + actionColumn + " = " + literal(indexed(described.GetAction()))
	if described.GetWithoutMachine() {
		made.where += " AND e.machine IS NOT TRUE"
	}
	return made
}

// The texts that a cast to a date or a time takes without an error: pg_input_is_valid, which could tell, came with
// version 16. The first part is a day that its month has, in a year that is not 0, the second a time of RFC 3339
// with an offset that PostgreSQL has. It takes a leap second for the next minute, and refuses a part of one.
const (
	dayPattern = `(?!0000)([0-9]{4}-((0[13578]|1[02])-(0[1-9]|[12][0-9]|3[01])|(0[469]|11)-(0[1-9]|[12][0-9]|30)|02-(0[1-9]|1[0-9]|2[0-8]))` +
		`|([0-9]{2}(0[48]|[2468][048]|[13579][26])|([02468][048]|[13579][26])00)-02-29)`
	timePattern    = `[Tt]([01][0-9]|2[0-3]):[0-5][0-9]:([0-5][0-9]([.][0-9]+)?|60([.]0+)?)([Zz]|[+-](0[0-9]|1[0-5]):[0-5][0-9])`
	decimalPattern = `-?[0-9]{1,29}([.][0-9]{1,9})?`
)

// propertyValue reads a property as its type. A CASE keeps a cast from a value it would fail on:
// https://www.postgresql.org/docs/current/functions-conditional.html#FUNCTIONS-CASE
func propertyValue(property *v1.WarehouseViewProperty) string {
	steps := make([]string, len(property.GetPath()))
	for i, step := range property.GetPath() {
		steps[i] = literal(step)
	}
	path := "ARRAY[" + strings.Join(steps, ", ") + "]"
	value, text := "(e.properties #> "+path+")", "(e.properties #>> "+path+")"
	is := func(kind string) string { return "jsonb_typeof(" + value + ") = '" + kind + "'" }
	written := func(pattern, kind string) string {
		return "CASE WHEN " + is("string") + " AND " + text + " ~ '^" + pattern + "$' THEN " + text + "::" + kind + " END"
	}
	items := "jsonb_array_elements(CASE WHEN " + is("array") + " THEN " + value + " ELSE '[]' END)"
	switch property.GetType() {
	case v1.WarehouseType_WAREHOUSE_TYPE_TEXT:
		return "CASE WHEN jsonb_typeof(" + value + ") IN ('string', 'number', 'boolean') THEN " + text + " END"
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:
		return wholeNumber(value)
	case v1.WarehouseType_WAREHOUSE_TYPE_NUMBER:
		return "CASE WHEN " + is("number") + " THEN " + value + "::double precision END"
	case v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:
		return "CASE WHEN " + is("boolean") + " THEN " + value + "::boolean END"
	case v1.WarehouseType_WAREHOUSE_TYPE_TIME:
		// The cast alone would round what is finer than a microsecond.
		return "CASE WHEN " + is("string") + " AND " + text + " ~ '^" + dayPattern + timePattern + "$' THEN regexp_replace(" + text +
			", '([.][0-9]{6})[0-9]+', '\\1')::timestamptz END"
	case v1.WarehouseType_WAREHOUSE_TYPE_DATE:
		return written(dayPattern, "date")
	case v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:
		return written(decimalPattern, "numeric")
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON:
		return "CASE WHEN " + is("object") + " THEN " + value + " ELSE '{}' END"
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST:
		return "coalesce((SELECT CASE WHEN count(whole) = count(*) THEN array_agg(whole ORDER BY place) END FROM (SELECT " +
			wholeNumber("item") + " AS whole, place FROM " + items + " WITH ORDINALITY AS list (item, place)) AS read), '{}')"
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
		return "CASE WHEN " + is("array") + " AND NOT EXISTS (SELECT FROM " + items + " AS list (item) WHERE jsonb_typeof(item) <> 'object') THEN " + value + " ELSE '[]' END"
	}
	panic(fmt.Sprintf("no way to read a property as %s", property.GetType()))
}

func wholeNumber(value string) string {
	return "CASE WHEN jsonb_typeof(" + value + ") = 'number' THEN CASE WHEN " + value + "::numeric = trunc(" + value + "::numeric) AND " +
		value + "::numeric BETWEEN -9223372036854775808 AND 9223372036854775807 THEN " + value + "::bigint END END"
}
