package integrations

import (
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// The columns of a table of Events that a view reads.
const (
	warehouseAction     = "action"
	warehouseMachine    = "machine"
	warehouseProperties = "properties"
)

var (
	// warehouseViewName is what every database takes for the name of a view and of its column. One with `__` is
	// left to the adapters, for the tables they keep beside those of the contract.
	warehouseViewName = regexp.MustCompile("^[a-z][a-z0-9_]{0,62}$")
	// warehousePropertyKey is safe to write in the path of any database.
	warehousePropertyKey = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{0,62}$")
)

// validWarehouseViews tells whether each view can be made over a table with the columns named, whose key is key.
func validWarehouseViews(views []*v1.WarehouseView, key string, named map[string]bool) bool {
	taken := make(map[string]bool, len(views))
	for _, view := range views {
		if taken[view.GetName()] || !validWarehouseView(view, key, named) {
			return false
		}
		taken[view.GetName()] = true
	}
	return true
}

func validWarehouseView(view *v1.WarehouseView, key string, named map[string]bool) bool {
	if !validWarehouseViewName(view.GetName()) || warehouseRecordOf(view.GetName()) != nil || view.GetAction() == "" ||
		!named[warehouseAction] || !named[warehouseProperties] || (view.GetWithoutMachine() && !named[warehouseMachine]) {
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
		if shown[property.GetName()] || !validWarehouseViewName(property.GetName()) || len(property.GetPath()) == 0 ||
			!known || property.GetType() == v1.WarehouseType_WAREHOUSE_TYPE_UNSPECIFIED {
			return false
		}
		for _, step := range property.GetPath() {
			if !warehousePropertyKey.MatchString(step) {
				return false
			}
		}
		shown[property.GetName()] = true
	}
	return shown[key]
}

func validWarehouseViewName(name string) bool {
	return warehouseViewName.MatchString(name) && !strings.Contains(name, "__")
}
