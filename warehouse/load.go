package warehouse

import (
	"regexp"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// maxRow is in bytes. One message of a load holds at least one row.
const maxRow = 3 << 20

// feedName is safe to write in the mark of a table in any database. The name of a reload has the same
// characters.
var feedName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

// ValidName tells whether name can be that of a feed or of a reload.
func ValidName(name string) bool { return feedName.MatchString(name) }

// ValidTarget tells whether a request names its feed and a table as the contract describes it, less
// the columns the caller left out.
func ValidTarget(target *v1.WarehouseTableTarget) bool {
	table := target.GetTable()
	record := specOf(table.GetName())
	if record == nil || !feedName.MatchString(target.GetFeed()) || (target.GetOauth() != nil && len(target.GetCredentials()) != 0) ||
		table.GetKeyColumn() != record.table.GetKeyColumn() || table.GetVersionColumn() != record.table.GetVersionColumn() ||
		table.GetContactColumn() != record.table.GetContactColumn() {
		return false
	}
	named := make(map[string]bool, len(table.GetColumns()))
	for _, column := range table.GetColumns() {
		if named[column.GetName()] || !proto.Equal(column, record.columns[column.GetName()]) {
			return false
		}
		named[column.GetName()] = true
	}
	return named[table.GetKeyColumn()] && named[table.GetVersionColumn()] && (table.GetContactColumn() == "" || named[table.GetContactColumn()]) &&
		validViews(target.GetViews(), table.GetKeyColumn(), named)
}

// ValidRow tells whether row is one of table that every database takes.
func ValidRow(table *v1.WarehouseTable, row *v1.WarehouseRow) bool {
	if proto.Size(row) > maxRow {
		return false
	}
	values, err := Values(table, row)
	if err != nil {
		return false
	}
	for i, column := range table.GetColumns() {
		switch column.GetName() {
		case table.GetKeyColumn():
			if values[i].(int64) <= 0 {
				return false
			}
		case table.GetVersionColumn():
			if values[i].(int64) < 0 {
				return false
			}
		}
	}
	return true
}
