package getcourse

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	maxEmail = 254
	maxName  = 200
	maxPhone = 32
)

var recordID = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// table is an export as GetCourse returns it: the titles of its columns, the same as in the file the
// account's own export makes, and its rows.
type table struct {
	columns map[string]int
	rows    [][]any
}

func tableOf(info json.RawMessage) (table, error) {
	var sent struct {
		Fields []string
		Items  [][]any
	}
	decoder := json.NewDecoder(bytes.NewReader(info))
	decoder.UseNumber()
	if decoder.Decode(&sent) != nil || sent.Items == nil {
		return table{}, errResponse
	}
	out := table{columns: map[string]int{}, rows: sent.Items}
	for index, title := range sent.Fields {
		title = strings.TrimSpace(title)
		// An additional field of the account may repeat a title; the service's own come first.
		if _, seen := out.columns[title]; !seen {
			out.columns[title] = index
		}
	}
	return out, nil
}

func (t table) has(titles ...string) bool {
	for _, title := range titles {
		if _, ok := t.columns[title]; !ok {
			return false
		}
	}
	return true
}

func text(row []any, index int) string {
	if index < 0 || index >= len(row) {
		return ""
	}
	switch value := row[index].(type) {
	case string:
		return strings.TrimSpace(value)
	case json.Number:
		return value.String()
	}
	return ""
}

func (t table) value(row []any, title string) string {
	index, ok := t.columns[title]
	if !ok {
		return ""
	}
	return text(row, index)
}

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

func address(value string) bool { return strings.Contains(value, "@") && len(value) <= maxEmail }

func skipped(id string, reason v1.SkippedRecordReason) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: id, Reason: reason}}}
}

func customer(t table, row []any) (*v1.ImportOperation, error) {
	if !t.has("id", "Email") {
		return nil, errResponse
	}
	id, email := t.value(row, "id"), t.value(row, "Email")
	if !recordID.MatchString(id) {
		return skipped("", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID), nil
	}
	if !address(email) {
		return skipped(id, v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID), nil
	}
	phone := t.value(row, "Телефон")
	if phone != "" {
		phone = cut(phonenumber.PickRegional(phone), maxPhone)
	}
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
		ExternalId: id, Email: email, Phone: phone,
		FirstName: cut(t.value(row, "Имя"), maxName), LastName: cut(t.value(row, "Фамилия"), maxName),
	}}}, nil
}
