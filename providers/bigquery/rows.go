package bigquery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/warehousemark"
)

const (
	// chunkBytes is what one request of an upload carries, a multiple of 256 KiB as Google asks:
	// https://docs.cloud.google.com/bigquery/docs/reference/api-uploads#resumable
	chunkBytes = 8 << 20
	// waitingPrefix begins the names of the columns of waiting rows, so that a query cannot take one for a column of
	// the table that the rows go into.
	waitingPrefix = "row__"
	// placeColumn is where a row was in the list: of two with the same version the later one wins.
	placeColumn = waitingPrefix + "_place"
	// maxMonths bounds the condition of a query. Rows of more months are looked for from the first to the last.
	maxMonths = 100
	// rowsLife is how long the rows of a call that broke off stay after its end.
	rowsLife = time.Hour
)

// waiting are the rows of a call on their way: a table of their own, which one load job fills. It never makes the
// table, so that one that comes after the call finds none.
// https://docs.cloud.google.com/bigquery/docs/batch-loading-data
type waiting struct {
	*session

	name  string
	table *v1.WarehouseTable

	job     jobReference
	address string
	buffer  bytes.Buffer
	sent    int64
	rows    int64
	// months are those of the rows of a partitioned table, each with its first and its last moment.
	months map[time.Time][2]time.Time
}

// await makes the table for rows that are to go into another one.
func (s *session) await(ctx context.Context, name string, table *v1.WarehouseTable, feed string) (*waiting, error) {
	columns := columnsOf(table)
	for i := range columns {
		columns[i].Name = waitingPrefix + columns[i].Name
		// The query that takes the rows from here reads the JSON, and can keep what it cannot read.
		if columns[i].Type == "JSON" {
			columns[i].Type = "STRING"
		}
	}
	w := &waiting{session: s, name: name, table: table, job: s.newJob(), months: map[time.Time][2]time.Time{}}
	_, err := s.make(ctx, &standing{
		Reference: s.reference(name), Description: warehousemark.Mark{Feed: feed}.Comment(feedsText),
		Schema:         &schema{append(columns, column{Name: placeColumn, Type: "INTEGER"})},
		ExpirationTime: expiry(deadline(ctx).Add(rowsLife)),
	})
	if err != nil {
		return nil, err
	}
	load := configuration(ctx, "load", map[string]any{
		"destinationTable": s.reference(name), "sourceFormat": "NEWLINE_DELIMITED_JSON",
		"createDisposition": "CREATE_NEVER", "writeDisposition": "WRITE_APPEND",
	})
	var answer exchange.Answer
	err = patiently(ctx, func() (err error) {
		answer, err = s.send(ctx, http.MethodPost, s.at(uploadURL, "jobs?uploadType=resumable"), nil,
			map[string]any{"jobReference": w.job, "configuration": load}, nil)
		return err
	})
	if err != nil {
		return w, err
	}
	// The token goes to that address too. Google names either of its two:
	// https://docs.cloud.google.com/bigquery/docs/reference/api-uploads
	w.address = answer.Header.Get("Location")
	if at, err := url.Parse(w.address); err != nil || at.User != nil || !strings.HasPrefix(w.address, host) && !strings.HasPrefix(w.address, sharedHost) {
		return w, &refusedError{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	}
	return w, nil
}

func (w *waiting) add(ctx context.Context, row *v1.WarehouseRow) error {
	values, err := integrations.WarehouseValues(w.table, row)
	if err != nil {
		return yieldedError{err}
	}
	w.rows++
	line := map[string]any{placeColumn: w.rows}
	for i, column := range w.table.GetColumns() {
		if at, ok := values[i].(time.Time); ok && partitioned(w.table) && column.GetName() == timeColumn {
			moment := within(at)
			values[i] = moment
			w.saw(moment)
		}
		// Google leaves out what a row does not name, and a null list is refused.
		if value := fit(column, values[i]); value != nil {
			line[waitingPrefix+column.GetName()] = value
		}
	}
	encoder := json.NewEncoder(&w.buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(line); err != nil {
		return fmt.Errorf("write a row: %w", err)
	}
	for w.buffer.Len() > chunkBytes {
		if err := w.upload(ctx, w.buffer.Next(chunkBytes), false); err != nil {
			return err
		}
	}
	return nil
}

func (w *waiting) saw(moment time.Time) {
	month := time.Date(moment.Year(), moment.Month(), 1, 0, 0, 0, 0, time.UTC)
	span, seen := w.months[month]
	if !seen || moment.Before(span[0]) {
		span[0] = moment
	}
	if !seen || moment.After(span[1]) {
		span[1] = moment
	}
	w.months[month] = span
}

// upload sends a part. A part that fails ends the call, and the caller sends the rows again.
func (w *waiting) upload(ctx context.Context, part []byte, last bool) error {
	end := w.sent + int64(len(part))
	total := "*"
	if last {
		total = strconv.FormatInt(end, 10)
	}
	// It is Resty's to read a body that is a slice, and it is done with it when it returns.
	answer, err := w.send(ctx, http.MethodPut, w.address, map[string]string{
		"Content-Type": "application/octet-stream", "Content-Range": fmt.Sprintf("bytes %d-%d/%s", w.sent, end-1, total),
	}, part, nil)
	w.sent = end
	if !last && answer.Status == http.StatusPermanentRedirect {
		// Google asks for the rest, and has all of this part.
		if answer.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", end-1) || answer.Header.Get("Range") == fmt.Sprintf("0-%d", end-1) {
			return nil
		}
		return &refusedError{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	}
	if err == nil && !last {
		return &refusedError{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	}
	return err
}

// arrive ends the upload and waits for the rows.
func (w *waiting) arrive(ctx context.Context) error {
	// Without an answer to the last part the job may be there.
	if err := w.upload(ctx, w.buffer.Bytes(), true); err != nil && !passing(err) {
		return err
	}
	_, err := w.wait(ctx, w.job, nil)
	return err
}

// between is the part of the table that the rows can be in. All versions of an Event have one time, so that only
// these months are read: https://docs.cloud.google.com/bigquery/docs/querying-partitioned-tables
func (w *waiting) between(alias string) string {
	if !partitioned(w.table) {
		return ""
	}
	months := make([]time.Time, 0, len(w.months))
	for month := range w.months {
		months = append(months, month)
	}
	slices.SortFunc(months, time.Time.Compare)
	spans := make([][2]time.Time, len(months))
	for i, month := range months {
		spans[i] = w.months[month]
	}
	if len(spans) > maxMonths {
		spans = [][2]time.Time{{spans[0][0], spans[len(spans)-1][1]}}
	}
	conditions := make([]string, len(spans))
	for i, span := range spans {
		conditions[i] = alias + "." + identifier(timeColumn) + " BETWEEN " + moment(span[0]) + " AND " + moment(span[1])
	}
	return "(" + strings.Join(conditions, " OR ") + ") AND "
}

func moment(at time.Time) string {
	return "TIMESTAMP '" + at.UTC().Format("2006-01-02 15:04:05.000000") + "+00'"
}

// settle puts the rows into their table. Those that stand there with a version not newer go, and what the table
// then lacks comes. No row is there twice at any time, for readers see the transaction whole.
func (w *waiting) settle(into string) []string {
	key, version := w.table.GetKeyColumn(), w.table.GetVersionColumn()
	from, waitingKey, waitingVersion := w.session.name(w.name), identifier(waitingPrefix+key), identifier(waitingPrefix+version)
	columns := columnsOf(w.table)
	read := make([]string, len(columns))
	for i, column := range columns {
		read[i] = identifier(waitingPrefix + column.Name)
		switch {
		case column.Type == "JSON" && column.Mode == "REPEATED":
			read[i] = "ARRAY(SELECT " + parsed("item") + " FROM UNNEST(" + read[i] + ") AS item WITH OFFSET AS place ORDER BY place)"
		case column.Type == "JSON":
			read[i] = parsed(read[i])
		}
	}
	return []string{
		"DELETE FROM " + w.session.name(into) + " AS held WHERE " + w.between("held") + "EXISTS (SELECT 1 FROM " + from +
			" WHERE " + waitingKey + " = held." + identifier(key) + " AND " + waitingVersion + " >= held." + identifier(version) + ")",
		"INSERT INTO " + w.session.name(into) + " (" + identifiers(namesOf(columns)) + ") SELECT " + strings.Join(read, ", ") +
			" FROM (SELECT * FROM " + from + " WHERE TRUE QUALIFY ROW_NUMBER() OVER (PARTITION BY " + waitingKey + " ORDER BY " + waitingVersion + " DESC, " + placeColumn + " DESC) = 1)" +
			" WHERE NOT EXISTS (SELECT 1 FROM " + w.session.name(into) + " AS held WHERE " + w.between("held") + "held." + identifier(key) + " = " + waitingKey + ")",
	}
}

// parsed reads the text of an object. One that BigQuery refuses, though it was read as JSON here, must not stop
// the feed. Digits that a double has no room for would be refused without the mode.
func parsed(text string) string {
	return "IF(" + text + " IS NULL, NULL, COALESCE(SAFE.PARSE_JSON(" + text + ", wide_number_mode=>'round'), JSON_OBJECT('unreadable', " + text + ")))"
}
