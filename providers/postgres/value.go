package postgres

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
)

// row has its values as PostgreSQL writes them, in the order of the columns. One that is empty is nil.
type row struct {
	id, version int64
	values      []*string
}

func rowOf(table *v1.WarehouseTable, given *v1.WarehouseRow) (row, error) {
	values, err := warehouse.Values(table, given)
	if err != nil {
		return row{}, err
	}
	out := row{values: make([]*string, len(values))}
	for i, column := range table.GetColumns() {
		// PostgreSQL has no year 0, and none of the columns is NOT NULL.
		if day, ok := values[i].(time.Time); values[i] == nil || ok && day.Year() == 0 {
			continue
		}
		switch column.GetName() {
		case table.GetKeyColumn():
			out.id, _ = values[i].(int64)
		case table.GetVersionColumn():
			out.version, _ = values[i].(int64)
		}
		written := textOf(values[i])
		if table.GetName() == eventsTable && column.GetName() == actionColumn {
			written = indexed(written)
		}
		out.values[i] = &written
	}
	return out, nil
}

func textOf(value any) string {
	switch value := value.(type) {
	case int64:
		return integer(value)
	case string:
		// A text of PostgreSQL has every character but this one.
		return strings.ReplaceAll(value, "\x00", "\uFFFD")
	case bool:
		return strconv.FormatBool(value)
	case time.Time:
		return value.Format("2006-01-02T15:04:05.999999Z07:00")
	case json.RawMessage:
		return fitJSON(value)
	case []int64:
		return "{" + joined(value, integer) + "}"
	case []json.RawMessage:
		objects := make([]json.RawMessage, len(value))
		for i, object := range value {
			objects[i] = json.RawMessage(fitJSON(object))
		}
		return encoded(objects)
	}
	return ""
}

// longestIndexed is in bytes. An index has room for 2704 of an entry, the time beside the action included.
const longestIndexed = 2000

// indexed is an action as the table and the views have it. A longer one is cut: the index would refuse its row, and
// with it all that come after. No other kind of index finds an action by a plain comparison and takes any text. See
// https://www.postgresql.org/docs/current/btree.html
func indexed(action string) string {
	action = textOf(action)
	if len(action) <= longestIndexed {
		return action
	}
	return strings.ToValidUTF8(action[:longestIndexed], "")
}

func integer(number int64) string { return strconv.FormatInt(number, 10) }

func joined[Item any](items []Item, write func(Item) string) string {
	written := make([]string, len(items))
	for i, item := range items {
		written[i] = write(item)
	}
	return strings.Join(written, ",")
}

// suspectJSON finds a zero byte, half a surrogate pair and a number that may not fit. An object with none of them
// goes as it is.
var suspectJSON = regexp.MustCompile(`\\u0000|\\u[dD][89a-fA-F]|[0-9]{300}|[0-9][eE]`)

// longestNumber is in characters. A numeric has a limit of digits after the point, which a longer one could pass.
const longestNumber = 1000

// fitJSON leaves an object as it is unless jsonb would refuse it, and with it every row that comes after: one row must
// not stop the feed. See https://www.postgresql.org/docs/current/datatype-json.html
func fitJSON(object json.RawMessage) string {
	if !suspectJSON.Match(object) {
		return string(object)
	}
	decoder := json.NewDecoder(bytes.NewReader(object))
	decoder.UseNumber()
	var value any
	// It was read as JSON before.
	if decoder.Decode(&value) != nil {
		return string(object)
	}
	return encoded(fitValue(value))
}

func encoded(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	// A value that was decoded can be encoded.
	_ = encoder.Encode(value)
	return string(bytes.TrimSpace(out.Bytes()))
}

func fitValue(value any) any {
	switch value := value.(type) {
	case string:
		return textOf(value)
	case json.Number:
		return fitNumber(value)
	case map[string]any:
		fitted := make(map[string]any, len(value))
		for key, item := range value {
			fitted[textOf(key)] = fitValue(item)
		}
		return fitted
	case []any:
		for i, item := range value {
			value[i] = fitValue(item)
		}
	}
	return value
}

// fitNumber keeps a number exact, unless it is past a double: such a one becomes a text, or 0 where it is too small,
// and a view can then read every number that is left.
func fitNumber(number json.Number) any {
	double, _ := strconv.ParseFloat(number.String(), 64)
	switch {
	case math.IsInf(double, 0):
		return number.String()
	case double == 0:
		return json.Number("0")
	case len(number) > longestNumber:
		return json.Number(strconv.FormatFloat(double, 'e', -1, 64))
	}
	return number
}
