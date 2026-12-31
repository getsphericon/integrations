package warehouse

import (
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The columns of a table of Events that a view reads.
const (
	actionColumn     = "action"
	machineColumn    = "machine"
	propertiesColumn = "properties"
)

var (
	// viewName is what every database takes for the name of a view and of its column. One with `__` is
	// left to the adapters, for the tables they keep beside those of the contract.
	viewName = regexp.MustCompile("^[a-z][a-z0-9_]{0,62}$")
	// propertyKey is safe to write in the path of any database.
	propertyKey = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{0,62}$")
)

// Placeholder matches a text that WarehouseViewProperty.without_placeholder leaves out. Go, PostgreSQL and ClickHouse
// read it alike.
const Placeholder = `^([{][^{}]+[}]|[{][{][^{}]+[}][}]|__[A-Z0-9_]+__)$`

// validViews tells whether each view can be made over table when it has the columns named.
func validViews(views []*v1.WarehouseView, table *v1.WarehouseTable, named map[string]bool) bool {
	taken := make(map[string]bool, len(views))
	for _, view := range views {
		if taken[view.GetName()] || !validView(view, table, named) {
			return false
		}
		taken[view.GetName()] = true
	}
	return true
}

func validView(view *v1.WarehouseView, table *v1.WarehouseTable, named map[string]bool) bool {
	if !validViewName(view.GetName()) || specOf(view.GetName()) != nil {
		return false
	}
	subject := view.GetSubject()
	if subject == nil && !validEvents(view, named) || subject != nil && !validSubject(view, table, named) {
		return false
	}
	shown := make(map[string]bool, len(view.GetColumns())+len(view.GetProperties()))
	for _, column := range view.GetColumns() {
		if shown[column] || !named[column] {
			return false
		}
		shown[column] = true
	}
	for _, property := range view.GetProperties() {
		_, known := v1.WarehouseType_name[int32(property.GetType())]
		if shown[property.GetName()] || !validViewName(property.GetName()) || len(property.GetPath()) == 0 ||
			!known || property.GetType() == v1.WarehouseType_WAREHOUSE_TYPE_UNSPECIFIED ||
			(property.GetWithoutPlaceholder() && property.GetType() != v1.WarehouseType_WAREHOUSE_TYPE_TEXT) {
			return false
		}
		for _, step := range property.GetPath() {
			if !propertyKey.MatchString(step) {
				return false
			}
		}
		shown[property.GetName()] = true
	}
	if subject != nil && (shown[subject.GetName()] || shown[subject.GetKnownById()]) {
		return false
	}
	return shown[table.GetKeyColumn()]
}

func validEvents(view *v1.WarehouseView, named map[string]bool) bool {
	return view.GetAction() != "" && named[actionColumn] && named[propertiesColumn] && (!view.GetWithoutMachine() || named[machineColumn])
}

func validSubject(view *v1.WarehouseView, table *v1.WarehouseTable, named map[string]bool) bool {
	subject := view.GetSubject()
	text := func(name string, nullable bool) bool {
		return named[name] && slices.ContainsFunc(table.GetColumns(), func(column *v1.WarehouseColumn) bool {
			return column.GetName() == name && column.GetType() == v1.WarehouseType_WAREHOUSE_TYPE_TEXT && column.GetNullable() == nullable
		})
	}
	return view.GetAction() == "" && !view.GetWithoutMachine() && len(view.GetProperties()) == 0 &&
		validViewName(subject.GetName()) && validViewName(subject.GetKnownById()) && subject.GetName() != subject.GetKnownById() &&
		text(subject.GetIdColumn(), true) && text(subject.GetNameColumn(), false)
}

func validViewName(name string) bool {
	return viewName.MatchString(name) && !strings.Contains(name, "__")
}
