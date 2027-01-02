package clickhouse

import (
	"fmt"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
	"github.com/getsphericon/integrations/warehouse"
	"github.com/samber/lo"
)

// eventRow names the table inside a view. ClickHouse lets the name of a view's column stand for its expression
// everywhere in the query, so a property that is named as a column of the table would take its place. No name of
// a view's column has `__`.
const eventRow = "events__row"

// view is one the adapter makes: its SELECT, and what its comment says to a person.
type view struct {
	name, query, text string
}

// create is a statement that makes the view, or puts it in the place of the present one.
func (v view) create(feed string, replace bool) string {
	verb := "CREATE VIEW "
	if replace {
		verb = "CREATE OR REPLACE VIEW "
	}
	return verb + identifier(v.name) + " AS " + v.query + " COMMENT " + literal(warehousemark.Mark{Feed: feed, View: warehousemark.Digest(v.query)}.Comment(v.text))
}

// pairView is what readers have in front of the rows of a table. FINAL gives them the newest version of each:
// https://clickhouse.com/docs/reference/engines/table-engines/mergetree-family/replacingmergetree
func pairView(at place, columns []string) view {
	return view{
		name: at.plain, text: "One row for each " + strings.ReplaceAll(strings.TrimSuffix(at.plain, "s"), "_", " ") + ".",
		query: "SELECT " + identifiers(columns) + " FROM " + identifier(at.rows) + " FINAL",
	}
}

// viewOver is a view of the contract over a table by the name that readers know.
func viewOver(table string, described *v1.WarehouseView) view {
	if described.GetSubject() != nil {
		return subjectView(table, described)
	}
	return eventView(table, described)
}

// subjectView joins each row that has a name alone to the one id that the table gives with the name. The names are
// read of the whole table: a condition on the view narrows the rows and not them. The id of the join can be NULL, so a
// row that finds none has NULL there whatever `join_use_nulls` a reader has.
func subjectView(table string, described *v1.WarehouseView) view {
	subject := described.GetSubject()
	id, name := identifier(subject.GetIdColumn()), identifier(subject.GetNameColumn())
	columns := lo.Map(described.GetColumns(), func(column string, _ int) string {
		return "each__row." + identifier(column) + " AS " + identifier(column)
	})
	columns = append(columns,
		"coalesce(each__row."+id+", named.id__only, each__row."+name+") AS "+identifier(subject.GetName()),
		"(each__row."+id+" IS NOT NULL OR named.id__only IS NOT NULL)::Bool AS "+identifier(subject.GetKnownById()))
	return view{
		name: described.GetName(), text: "The rows of " + table + ", each with what it is about.",
		query: "SELECT " + strings.Join(columns, ", ") + " FROM " + identifier(table) + " AS each__row LEFT JOIN (SELECT " + name + " AS name__same, min(" + id +
			") AS id__only FROM " + identifier(table) + " WHERE " + id + " IS NOT NULL GROUP BY " + name + " HAVING min(" + id + ") = max(" + id +
			")) AS named ON each__row." + name + " = named.name__same",
	}
}

// eventView shows the Events of a table with the columns of the Events.
func eventView(table string, described *v1.WarehouseView) view {
	columns := lo.Map(described.GetColumns(), func(column string, _ int) string {
		return eventRow + "." + identifier(column) + " AS " + identifier(column)
	})
	for _, property := range described.GetProperties() {
		value := propertyValue(property)
		if property.GetWithoutPlaceholder() {
			value = "if(match(ifNull(" + value + ", ''), " + literal(warehouse.Placeholder) + "), NULL, " + value + ")"
		}
		columns = append(columns, value+" AS "+identifier(property.GetName()))
	}
	query := "SELECT " + strings.Join(columns, ", ") + " FROM " + identifier(table) + " AS " + eventRow +
		" WHERE " + eventRow + ".action = " + literal(described.GetAction())
	if described.GetWithoutMachine() {
		query += " AND NOT " + eventRow + ".machine"
	}
	return view{name: described.GetName(), query: query, text: "The events of one action, with their properties as columns."}
}

// propertyValue reads a property as its type. A value in a JSON column keeps the type it was written with, so a
// property has another one from row to row: a whole number is an Int64 and `.:Float64` finds nothing in it. See
// https://clickhouse.com/docs/reference/data-types/newjson
func propertyValue(property *v1.WarehouseViewProperty) string {
	path := joinedPath(property.GetPath())
	value := eventRow + ".properties." + path
	text := value + ".:String"
	switch property.GetType() {
	case v1.WarehouseType_WAREHOUSE_TYPE_TEXT:
		return "if(dynamicType(" + value + ") IN ('String', 'Int64', 'UInt64', 'Float64', 'Bool'), toString(" + value + "), NULL)"
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:
		return value + ".:Int64"
	case v1.WarehouseType_WAREHOUSE_TYPE_NUMBER:
		return "if(dynamicType(" + value + ") IN ('Int64', 'UInt64', 'Float64'), " + value + ", NULL)::Nullable(Float64)"
	case v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:
		return value + ".:Bool"
	case v1.WarehouseType_WAREHOUSE_TYPE_TIME:
		// The function alone takes many other forms too.
		return "if(match(" + text + `, '^\\d{4}-\\d\\d-\\d\\d[Tt]\\d\\d:\\d\\d:\\d\\d(\\.\\d+)?([Zz]|[+-]\\d\\d:\\d\\d)$'), parseDateTime64BestEffortOrNull(` + text + ", 6, 'UTC'), NULL)"
	case v1.WarehouseType_WAREHOUSE_TYPE_DATE:
		// The function alone moves a day that a month does not have to the next month.
		return "if(toString(toDate32OrNull(" + text + ")) = " + text + ", toDate32OrNull(" + text + "), NULL)"
	case v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:
		// The function alone cuts off the digits past the ninth.
		return "if(match(" + text + `, '^-?\\d{1,29}(\\.\\d{1,9})?$'), toDecimal128OrNull(` + text + ", 9), NULL)"
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON:
		return eventRow + ".properties.^" + path
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST:
		// A list can be kept as one of the type of a list before it in the same insert.
		return completeList(property,
			value+".:`Array(Nullable(Int64))`",
			"arrayMap(x -> accurateCastOrNull(x, 'Int64'), "+value+".:`Array(Nullable(UInt64))`)",
			"arrayMap(x -> accurateCastOrNull(x, 'Int64'), "+value+".:`Array(Nullable(Float64))`)",
			"arrayMap(x -> dynamicElement(x, 'Int64'), "+value+".:`Array(Dynamic)`)")
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
		return completeList(property,
			value+".:`Array(JSON)`",
			value+".:`Array(Nullable(JSON))`",
			"arrayMap(x -> dynamicElement(x, 'JSON'), "+value+".:`Array(Dynamic)`)")
	}
	panic(fmt.Sprintf("no way to read a property as %s", property.GetType()))
}

// completeList is the one of readings that has items, or no items when one of them has another type.
func completeList(property *v1.WarehouseViewProperty, readings ...string) string {
	items := identifier(property.GetName() + "__items")
	return "if(arrayExists(x -> x IS NULL, arrayConcat(" + strings.Join(readings, ", ") + ") AS " + items + "), [], arrayMap(x -> assumeNotNull(x), " + items + "))"
}

func joinedPath(path []string) string {
	return strings.ReplaceAll(identifiers(path), ", ", ".")
}
