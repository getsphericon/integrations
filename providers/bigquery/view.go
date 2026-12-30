package bigquery

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
)

const viewText = "The events of one action, with their properties as columns."

// view is one the adapter makes.
type view struct{ name, query string }

// makeView makes the view, or gives the present one this query. It stays the same view, with its grants:
// https://docs.cloud.google.com/bigquery/docs/updating-views
func (s *session) makeView(ctx context.Context, made view, feed string, present *standing) error {
	mark := warehousemark.Mark{Feed: feed, View: warehousemark.Digest(made.query)}
	definition := &viewDefinition{Query: made.query}
	if present == nil {
		_, err := s.make(ctx, &standing{Reference: s.reference(made.name), Description: mark.Comment(viewText), View: definition})
		return err
	}
	if present.mark() == mark {
		return nil
	}
	return s.patch(ctx, present, map[string]any{"description": mark.Comment(viewText), "view": definition})
}

// eventView shows the Events of one action.
func (s *session) eventView(table string, described *v1.WarehouseView) view {
	var columns []string
	for _, column := range described.GetColumns() {
		columns = append(columns, "e."+identifier(column)+" AS "+identifier(column))
	}
	for _, property := range described.GetProperties() {
		columns = append(columns, propertyValue(property)+" AS "+identifier(property.GetName()))
	}
	query := "SELECT " + strings.Join(columns, ", ") + " FROM " + s.name(table) + " AS e WHERE e." + actionColumn + " = " + literal(textOf(described.GetAction()))
	if described.GetWithoutMachine() {
		query += " AND e.machine IS NOT TRUE"
	}
	return view{described.GetName(), query}
}

const (
	momentPattern  = `r'^\d{4}-\d\d-\d\d[Tt]\d\d:\d\d:\d\d(\.\d+)?([Zz]|[+-]\d\d:\d\d)$'`
	datePattern    = `r'^\d{4}-\d\d-\d\d$'`
	decimalPattern = `r'^-?\d{1,29}(\.\d{1,9})?$'`
	// A double that is whole is written with a zero after the point.
	wholePattern = `r'^-?\d+(\.0)?$'`
)

// propertyValue reads a property as its type. Every function here gives NULL for a value it cannot read: a value of
// a wrong type must not fail the query of whoever reads the view. The keys of a path are safe in it. See
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/json_functions
func propertyValue(property *v1.WarehouseViewProperty) string {
	value := "JSON_QUERY(e.properties, '$." + strings.Join(property.GetPath(), ".") + "')"
	written, text := "TO_JSON_STRING("+value+")", "SAFE.STRING("+value+")"
	matching := func(pattern, kind string) string {
		return "SAFE_CAST(IF(REGEXP_CONTAINS(" + text + ", " + pattern + "), " + text + ", NULL) AS " + kind + ")"
	}
	items := "UNNEST(JSON_QUERY_ARRAY(" + value + "))"
	switch property.GetType() {
	case v1.WarehouseType_WAREHOUSE_TYPE_TEXT:
		return "LAX_STRING(" + value + ")"
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:
		return wholeNumber(written)
	case v1.WarehouseType_WAREHOUSE_TYPE_NUMBER:
		return "SAFE.FLOAT64(" + value + ")"
	case v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:
		return "CASE " + written + " WHEN 'true' THEN TRUE WHEN 'false' THEN FALSE END"
	case v1.WarehouseType_WAREHOUSE_TYPE_TIME:
		// A cast fails on more than six digits of a second.
		return "SAFE_CAST(IF(REGEXP_CONTAINS(" + text + ", " + momentPattern + "), CONCAT(REGEXP_EXTRACT(" + text + `, r'^.{19}(?:\.\d{1,6})?'), REGEXP_EXTRACT(` + text + `, r'(?:[Zz]|[+-]\d\d:\d\d)$')), NULL) AS TIMESTAMP)`
	case v1.WarehouseType_WAREHOUSE_TYPE_DATE:
		return matching(datePattern, "DATE")
	case v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:
		return matching(decimalPattern, "NUMERIC")
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON:
		return "IF(STARTS_WITH(" + written + ", '{'), " + value + ", JSON '{}')"
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST:
		return "ARRAY(SELECT " + wholeNumber("TO_JSON_STRING(item)") + " FROM " + items + " AS item WITH OFFSET AS place WHERE NOT EXISTS (SELECT 1 FROM " +
			items + " AS other WHERE " + wholeNumber("TO_JSON_STRING(other)") + " IS NULL) ORDER BY place)"
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
		return "ARRAY(SELECT item FROM " + items + " AS item WITH OFFSET AS place WHERE NOT EXISTS (SELECT 1 FROM " +
			items + " AS other WHERE NOT STARTS_WITH(TO_JSON_STRING(other), '{')) ORDER BY place)"
	}
	panic(fmt.Sprintf("no way to read a property as %s", property.GetType()))
}

func wholeNumber(written string) string {
	return "IF(REGEXP_CONTAINS(" + written + ", " + wholePattern + "), SAFE_CAST(REGEXP_REPLACE(" + written + `, r'\.0$', '') AS INT64), NULL)`
}
