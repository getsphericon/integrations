package integrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	warehouseKey     = "id"
	warehouseVersion = "version"
)

// warehouseRecord is a table of a Warehouse feed as the message of its rows describes it.
type warehouseRecord struct {
	row     protoreflect.FullName
	table   *v1.WarehouseTable
	columns map[string]*v1.WarehouseColumn
	fields  map[string]protoreflect.FieldDescriptor
}

// warehouseRow is the oneof that holds a row, whatever its table.
var warehouseRow = (*v1.WarehouseRow)(nil).ProtoReflect().Descriptor().Oneofs().ByName("row")

// warehouseRecords are the tables in the order of WarehouseRow.
var warehouseRecords = sync.OnceValue(func() []*warehouseRecord {
	rows := warehouseRow.Fields()
	records := make([]*warehouseRecord, rows.Len())
	for i := range rows.Len() {
		records[i] = describeWarehouseTable(rows.Get(i).Message())
	}
	return records
})

func describeWarehouseTable(row protoreflect.MessageDescriptor) *warehouseRecord {
	options := proto.GetExtension(row.Options(), v1.E_WarehouseTable).(*v1.WarehouseTableOptions)
	record := &warehouseRecord{
		row: row.FullName(),
		table: &v1.WarehouseTable{
			Name: options.GetName(), KeyColumn: warehouseKey, VersionColumn: warehouseVersion, ContactColumn: options.GetContactColumn(),
		},
		columns: map[string]*v1.WarehouseColumn{}, fields: map[string]protoreflect.FieldDescriptor{},
	}
	fields := row.Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		column := &v1.WarehouseColumn{Name: string(field.Name()), Type: warehouseType(field), Nullable: field.HasOptionalKeyword()}
		record.table.Columns = append(record.table.Columns, column)
		record.columns[column.GetName()], record.fields[column.GetName()] = column, field
	}
	return record
}

// warehouseType is the type of a field's column. A field that has none is a mistake in the contract itself.
func warehouseType(field protoreflect.FieldDescriptor) v1.WarehouseType {
	if named := proto.GetExtension(field.Options(), v1.E_WarehouseType).(v1.WarehouseType); named != v1.WarehouseType_WAREHOUSE_TYPE_UNSPECIFIED {
		return named
	}
	switch {
	case field.Kind() == protoreflect.Int64Kind && field.IsList():
		return v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST
	case field.IsList():
	case field.Kind() == protoreflect.Int64Kind:
		return v1.WarehouseType_WAREHOUSE_TYPE_INTEGER
	case field.Kind() == protoreflect.StringKind:
		return v1.WarehouseType_WAREHOUSE_TYPE_TEXT
	case field.Kind() == protoreflect.BoolKind:
		return v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN
	case field.Kind() == protoreflect.MessageKind && field.Message().FullName() == "google.protobuf.Timestamp":
		return v1.WarehouseType_WAREHOUSE_TYPE_TIME
	}
	panic(fmt.Sprintf("no column type for %s", field.FullName()))
}

func warehouseRecordOf(name string) *warehouseRecord {
	for _, record := range warehouseRecords() {
		if record.table.GetName() == name {
			return record
		}
	}
	return nil
}

// WarehouseTables describe the tables of a Warehouse feed, read from the messages of their rows. A caller
// names one of them in each load.
func WarehouseTables() []*v1.WarehouseTable {
	tables := make([]*v1.WarehouseTable, len(warehouseRecords()))
	for i, record := range warehouseRecords() {
		tables[i] = proto.CloneOf(record.table)
	}
	return tables
}

// WarehouseValues are the values of row in the order of the columns of table, for an adapter to insert. A
// value is nil where a nullable column is empty, and otherwise by the type of its column:
//
//	INTEGER       int64
//	TEXT          string
//	BOOLEAN       bool
//	TIME          time.Time in UTC, cut to the microsecond
//	DATE          time.Time, midnight in UTC
//	DECIMAL       string, as the caller wrote it
//	JSON          json.RawMessage
//	INTEGER_LIST  []int64, never nil
//	JSON_LIST     []json.RawMessage, never nil
//
// No table has a NUMBER.
//
// A row of another table, or with a value its column does not take, is ErrInvalidRequest. The rows an
// executor hands to an adapter have none of either.
func WarehouseValues(table *v1.WarehouseTable, row *v1.WarehouseRow) ([]any, error) {
	record := warehouseRecordOf(table.GetName())
	message := row.ProtoReflect()
	held := message.WhichOneof(warehouseRow)
	if record == nil || held == nil || record.row != held.Message().FullName() {
		return nil, ErrInvalidRequest
	}
	fields := message.Get(held).Message()
	values := make([]any, len(table.GetColumns()))
	for i, column := range table.GetColumns() {
		field := record.fields[column.GetName()]
		if field == nil {
			return nil, ErrInvalidRequest
		}
		if field.HasPresence() && !fields.Has(field) {
			if !column.GetNullable() {
				return nil, ErrInvalidRequest
			}
			continue
		}
		value, ok := warehouseValue(column.GetType(), fields.Get(field))
		if !ok {
			return nil, ErrInvalidRequest
		}
		values[i] = value
	}
	return values, nil
}

// warehouseDecimal is what every database holds exactly in a decimal of 38 digits, 9 of them after the point.
var warehouseDecimal = regexp.MustCompile(`^-?[0-9]{1,29}(\.[0-9]{1,9})?$`)

func warehouseValue(kind v1.WarehouseType, value protoreflect.Value) (any, bool) {
	switch kind {
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:
		return value.Int(), true
	case v1.WarehouseType_WAREHOUSE_TYPE_TEXT:
		return value.String(), utf8.ValidString(value.String())
	case v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:
		return value.Bool(), true
	case v1.WarehouseType_WAREHOUSE_TYPE_TIME:
		moment, ok := value.Message().Interface().(*timestamppb.Timestamp)
		return moment.AsTime().Truncate(time.Microsecond), ok && moment.IsValid()
	case v1.WarehouseType_WAREHOUSE_TYPE_DATE:
		date, err := time.Parse(time.DateOnly, value.String())
		return date, err == nil
	case v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:
		return value.String(), warehouseDecimal.MatchString(value.String())
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON:
		return warehouseJSON(value.String())
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST:
		list := value.List()
		integers := make([]int64, list.Len())
		for i := range integers {
			integers[i] = list.Get(i).Int()
		}
		return integers, true
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
		list := value.List()
		objects := make([]json.RawMessage, list.Len())
		for i := range objects {
			object, ok := warehouseJSON(list.Get(i).String())
			if !ok {
				return nil, false
			}
			objects[i] = object
		}
		return objects, true
	default:
		return nil, false
	}
}

// warehouseJSON takes an object alone: not every database has a type for another JSON value.
func warehouseJSON(text string) (json.RawMessage, bool) {
	object := json.RawMessage(text)
	return object, utf8.ValidString(text) && json.Valid(object) && bytes.HasPrefix(bytes.TrimLeft(object, " \t\r\n"), []byte("{"))
}
