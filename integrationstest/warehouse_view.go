package integrationstest

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
)

// decimalText is a decimal of the contract.
var decimalText = regexp.MustCompile(`^-?[0-9]{1,29}(\.[0-9]{1,9})?$`)

var placeholder = regexp.MustCompile(warehouse.Placeholder)

type warehouseView struct {
	// feed is the mark, empty on a view of somebody else's.
	feed string
	// over is the name of the table it reads.
	over string
	// made is its description. One of somebody else's has neither an action nor a subject, and shows every row.
	made *v1.WarehouseView
}

func (v *warehouseView) read(rows []map[string]any) []map[string]any {
	var shown []map[string]any
	subject := v.made.GetSubject()
	// ids are those that the rows give with each name.
	ids := map[any]map[any]bool{}
	for _, row := range rows {
		if id, name := row[subject.GetIdColumn()], row[subject.GetNameColumn()]; id != nil {
			if ids[name] == nil {
				ids[name] = map[any]bool{}
			}
			ids[name][id] = true
		}
	}
	for _, row := range rows {
		if (v.made.GetAction() != "" && row["action"] != v.made.GetAction()) || (v.made.GetWithoutMachine() && row["machine"] == true) {
			continue
		}
		values := make(map[string]any, len(v.made.GetColumns())+len(v.made.GetProperties()))
		for _, column := range v.made.GetColumns() {
			values[column] = row[column]
		}
		// There is nothing in the column of a row that was loaded without it.
		properties, _ := row["properties"].(json.RawMessage)
		for _, property := range v.made.GetProperties() {
			values[property.GetName()] = warehouseProperty(property, properties)
			if text, ok := values[property.GetName()].(string); ok && property.GetWithoutPlaceholder() && placeholder.MatchString(text) {
				values[property.GetName()] = nil
			}
		}
		if subject != nil {
			about := row[subject.GetIdColumn()]
			if named := ids[row[subject.GetNameColumn()]]; about == nil && len(named) == 1 {
				for id := range named {
					about = id
				}
			}
			values[subject.GetKnownById()] = about != nil
			if about == nil {
				about = row[subject.GetNameColumn()]
			}
			values[subject.GetName()] = about
		}
		shown = append(shown, values)
	}
	return shown
}

// warehouseProperty reads a property as WarehouseViewProperty describes it.
func warehouseProperty(property *v1.WarehouseViewProperty, value json.RawMessage) any {
	for _, key := range property.GetPath() {
		var object map[string]json.RawMessage
		if json.Unmarshal(value, &object) != nil {
			value = nil
			break
		}
		value = object[key]
	}
	value = bytes.TrimSpace(value)
	switch property.GetType() {
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON:
		if !isJSONObject(value) {
			return json.RawMessage(`{}`)
		}
		return value
	case v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:
		objects := []json.RawMessage{}
		for _, item := range jsonItems(value) {
			if !isJSONObject(item) {
				return []json.RawMessage{}
			}
			objects = append(objects, item)
		}
		return objects
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST:
		integers := []int64{}
		for _, item := range jsonItems(value) {
			integer, err := strconv.ParseInt(string(item), 10, 64)
			if err != nil {
				return []int64{}
			}
			integers = append(integers, integer)
		}
		return integers
	}
	var scalar any
	if len(value) == 0 || json.Unmarshal(value, &scalar) != nil {
		return nil
	}
	return warehouseScalar(property.GetType(), value, scalar)
}

// warehouseScalar is nil for a value of another type. raw is value as it is written.
func warehouseScalar(kind v1.WarehouseType, raw json.RawMessage, value any) any {
	text, isText := value.(string)
	number, isNumber := value.(float64)
	boolean, isBoolean := value.(bool)
	switch kind {
	case v1.WarehouseType_WAREHOUSE_TYPE_TEXT:
		switch {
		case isText:
			return text
		case isNumber, isBoolean:
			return string(raw)
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:
		if integer, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
			return integer
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_NUMBER:
		if isNumber {
			return number
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:
		if isBoolean {
			return boolean
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_TIME:
		if moment, err := time.Parse(time.RFC3339, text); err == nil {
			return moment.UTC().Truncate(time.Microsecond)
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_DATE:
		if date, err := time.Parse(time.DateOnly, text); err == nil {
			return date
		}
	case v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:
		if decimalText.MatchString(text) {
			return text
		}
	}
	return nil
}

func isJSONObject(value json.RawMessage) bool { return bytes.HasPrefix(value, []byte("{")) }

// jsonItems are none for a value that is no list.
func jsonItems(value json.RawMessage) []json.RawMessage {
	var items []json.RawMessage
	if len(value) == 0 || json.Unmarshal(value, &items) != nil {
		return nil
	}
	return items
}
