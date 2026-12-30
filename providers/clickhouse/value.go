package clickhouse

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var (
	// What every server and the client keep. Only the newest servers have a longer range.
	firstTime = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
	lastTime  = time.Date(2261, time.December, 31, 23, 59, 59, 999999000, time.UTC)
	lastDate  = time.Date(2299, time.December, 31, 0, 0, 0, 0, time.UTC)

	// suspectJSON finds a number that may not fit and half a surrogate pair. An object without either goes as
	// it is.
	suspectJSON = regexp.MustCompile(`[0-9]{19}|[0-9][eE]|\\u[dD][89a-fA-F]`)
)

// maxNesting is far below the depth at which the server refuses an object.
const maxNesting = 200

// fit changes the values that would fail the insert, and with it every row that comes after: one row must not
// stop the feed.
func fit(columns []*v1.WarehouseColumn, values []any) {
	for i, column := range columns {
		switch value := values[i].(type) {
		case time.Time:
			last := lastTime
			if column.GetType() == v1.WarehouseType_WAREHOUSE_TYPE_DATE {
				last = lastDate
			}
			if within := earliest(latest(value, firstTime), last); !within.Equal(value) {
				values[i] = within
				if column.GetNullable() {
					values[i] = nil
				}
			}
		case json.RawMessage:
			values[i] = fitJSON(value)
		case []json.RawMessage:
			objects := make([]string, len(value))
			for j, object := range value {
				objects[j] = fitJSON(object)
			}
			values[i] = objects
		}
	}
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// fitJSON leaves an object as it is unless ClickHouse would refuse it: a whole number past 64 bits becomes the
// nearest double, one past a double a text, and what is nested too deeply its JSON as a text.
func fitJSON(object json.RawMessage) string {
	if !suspectJSON.Match(object) && bytes.Count(object, []byte("{"))+bytes.Count(object, []byte("[")) <= maxNesting {
		return string(object)
	}
	decoder := json.NewDecoder(bytes.NewReader(object))
	decoder.UseNumber()
	var value any
	// It was read as JSON before.
	if decoder.Decode(&value) != nil {
		return string(object)
	}
	return encoded(fitValue(value, 0))
}

func fitValue(value any, depth int) any {
	switch value := value.(type) {
	case json.Number:
		return fitNumber(value)
	case map[string]any:
		if depth == maxNesting {
			return encoded(value)
		}
		for key, item := range value {
			value[key] = fitValue(item, depth+1)
		}
	case []any:
		if depth == maxNesting {
			return encoded(value)
		}
		for i, item := range value {
			value[i] = fitValue(item, depth+1)
		}
	}
	return value
}

func fitNumber(number json.Number) any {
	text := number.String()
	if _, err := strconv.ParseInt(text, 10, 64); err == nil {
		return number
	}
	if _, err := strconv.ParseUint(text, 10, 64); err == nil {
		return number
	}
	double, _ := strconv.ParseFloat(text, 64)
	if math.IsInf(double, 0) {
		return text
	}
	return json.Number(strconv.FormatFloat(double, 'e', -1, 64))
}

func encoded(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	// A value that was decoded can be encoded.
	_ = encoder.Encode(value)
	return string(bytes.TrimSpace(out.Bytes()))
}
