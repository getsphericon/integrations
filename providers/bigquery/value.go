package bigquery

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

var (
	// What DML takes in a table that is partitioned by time:
	// https://docs.cloud.google.com/bigquery/docs/using-dml-with-partitioned-tables
	firstMoment = time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC)
	lastMoment  = time.Date(2159, time.December, 31, 23, 59, 59, 999999000, time.UTC)

	// suspectJSON finds a zero byte, half a surrogate pair and a number that may not fit. An object without any of
	// them goes as it is.
	suspectJSON = regexp.MustCompile(`\\u0000|\\u[dD][89a-fA-F]|[0-9]{16}|[0-9][eE]`)
)

// maxNesting is far below the 500 at which BigQuery refuses an object.
const maxNesting = 200

const momentLayout = "2006-01-02T15:04:05.000000Z"

// textOf is a text without a zero byte, which does not go through every tool that reads the table.
func textOf(text string) string { return strings.ReplaceAll(text, "\x00", "\uFFFD") }

// fit writes a value as a load job reads it, and changes one that BigQuery would refuse: one row must not stop the
// feed. https://docs.cloud.google.com/bigquery/docs/loading-data-cloud-storage-json#details_of_loading_json_data
func fit(column *v1.WarehouseColumn, value any) any {
	switch value := value.(type) {
	// As a number it may lose what is past 53 bits:
	// https://docs.cloud.google.com/bigquery/docs/loading-data-cloud-storage-json#limitations
	case int64:
		return strconv.FormatInt(value, 10)
	case []int64:
		texts := make([]string, len(value))
		for i, item := range value {
			texts[i] = strconv.FormatInt(item, 10)
		}
		return texts
	case string:
		return textOf(value)
	case time.Time:
		if column.GetType() != v1.WarehouseType_WAREHOUSE_TYPE_DATE {
			return value.UTC().Format(momentLayout)
		}
		if value.Year() < 1 || value.Year() > 9999 {
			return nil
		}
		return value.Format(time.DateOnly)
	case json.RawMessage:
		return fitJSON(value)
	case []json.RawMessage:
		objects := make([]string, len(value))
		for i, object := range value {
			objects[i] = fitJSON(object)
		}
		return objects
	}
	return value
}

// within moves a time to the nearest that a partitioned table takes.
func within(at time.Time) time.Time {
	switch {
	case at.Before(firstMoment):
		return firstMoment
	case at.After(lastMoment):
		return lastMoment
	}
	return at.UTC().Truncate(time.Microsecond)
}

// fitJSON leaves an object as it is unless BigQuery would refuse it or write a number of it in another way:
// https://docs.cloud.google.com/bigquery/docs/json-data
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
	case string:
		return textOf(value)
	case json.Number:
		return fitNumber(value)
	case map[string]any:
		if depth == maxNesting {
			return textOf(encoded(value))
		}
		fitted := make(map[string]any, len(value))
		for key, item := range value {
			fitted[textOf(key)] = fitValue(item, depth+1)
		}
		return fitted
	case []any:
		if depth == maxNesting {
			return textOf(encoded(value))
		}
		for i, item := range value {
			value[i] = fitValue(item, depth+1)
		}
	}
	return value
}

// longestWhole is in digits, far more than 64 bits have.
const longestWhole = 25

// fitNumber keeps a whole number of 64 bits exact, however it is written, and gives any other the nearest double.
// Past a double it becomes a text.
func fitNumber(number json.Number) any {
	double, _ := number.Float64()
	if math.IsInf(double, 0) {
		return number.String()
	}
	if math.Abs(double) < 1e20 && len(number) <= longestWhole {
		if exact, ok := new(big.Rat).SetString(number.String()); ok && exact.IsInt() && (exact.Num().IsInt64() || exact.Num().IsUint64()) {
			return json.Number(exact.Num().String())
		}
	}
	if double == 0 {
		return 0
	}
	return double
}

func encoded(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	// A value that was decoded can be encoded.
	_ = encoder.Encode(value)
	return string(bytes.TrimSpace(out.Bytes()))
}
