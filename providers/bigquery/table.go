package bigquery

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/warehousemark"
)

const (
	eventsTable  = "events"
	actionColumn = "action"
	timeColumn   = "occurred_at"

	// What stands beside a table, each followed by a random text. A name is never used twice, so a job that comes
	// late finds nothing under it.
	besideInfix = "__new_"
	rowsInfix   = "__rows_"

	readersText = "One row for each of them, in its newest version."
	feedsText   = "Not for reading: it is dropped when the data is loaded."
)

func besideName(table string) string { return table + besideInfix + strings.ToLower(rand.Text()) }
func rowsName(table string) string   { return table + rowsInfix + strings.ToLower(rand.Text()) }

func identifier(name string) string { return "`" + name + "`" }

// name is a table as a query has it.
func (s *session) name(table string) string {
	return identifier(s.project + "." + s.dataset + "." + table)
}

func literal(text string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`).Replace(text) + "'"
}

func identifiers(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = identifier(name)
	}
	return strings.Join(quoted, ", ")
}

// column is one of a table: https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables#tablefieldschema
type column struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Mode string `json:"mode,omitempty"`

	PolicyTags struct {
		Names []string `json:"names,omitempty"`
	} `json:"policyTags,omitzero"`
	DataPolicies   []any `json:"dataPolicies,omitempty"`
	DataPolicyList struct {
		DataPolicies []any `json:"dataPolicies,omitempty"`
	} `json:"dataPolicyList,omitzero"`
}

// guarded tells whether not everybody who reads the table may read the column.
func (c column) guarded() bool {
	return len(c.PolicyTags.Names)+len(c.DataPolicies)+len(c.DataPolicyList.DataPolicies) != 0
}

// sql is the column's type in a statement.
func (c column) sql() string {
	kind := map[string]string{"INTEGER": "INT64", "BOOLEAN": "BOOL"}[c.Type]
	if kind == "" {
		kind = c.Type
	}
	if c.Mode == "REPEATED" {
		return "ARRAY<" + kind + ">"
	}
	return kind
}

// columnsOf has a type for every type of the contract that a table has. No column but the key is declared as never
// empty: a caller may leave one out.
func columnsOf(table *v1.WarehouseTable) []column {
	columns := make([]column, len(table.GetColumns()))
	for i, described := range table.GetColumns() {
		made := map[v1.WarehouseType]column{
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER:      {Type: "INTEGER"},
			v1.WarehouseType_WAREHOUSE_TYPE_TEXT:         {Type: "STRING"},
			v1.WarehouseType_WAREHOUSE_TYPE_BOOLEAN:      {Type: "BOOLEAN"},
			v1.WarehouseType_WAREHOUSE_TYPE_TIME:         {Type: "TIMESTAMP"},
			v1.WarehouseType_WAREHOUSE_TYPE_DATE:         {Type: "DATE"},
			v1.WarehouseType_WAREHOUSE_TYPE_DECIMAL:      {Type: "NUMERIC"},
			v1.WarehouseType_WAREHOUSE_TYPE_JSON:         {Type: "JSON"},
			v1.WarehouseType_WAREHOUSE_TYPE_INTEGER_LIST: {Type: "INTEGER", Mode: "REPEATED"},
			v1.WarehouseType_WAREHOUSE_TYPE_JSON_LIST:    {Type: "JSON", Mode: "REPEATED"},
		}[described.GetType()]
		made.Name = described.GetName()
		if made.Name == table.GetKeyColumn() {
			made.Mode = "REQUIRED"
		}
		columns[i] = made
	}
	return columns
}

func namesOf(columns []column) []string {
	names := make([]string, len(columns))
	for i, column := range columns {
		names[i] = column.Name
	}
	return names
}

// lacking are the columns of wanted that have no column of their name.
func lacking(columns, wanted []column) []column {
	names := namesOf(columns)
	return slices.DeleteFunc(slices.Clone(wanted), func(wanted column) bool { return slices.Contains(names, wanted.Name) })
}

type tableReference struct {
	ProjectID string `json:"projectId"`
	DatasetID string `json:"datasetId"`
	TableID   string `json:"tableId"`
}

func (s *session) reference(table string) tableReference {
	return tableReference{ProjectID: s.project, DatasetID: s.dataset, TableID: table}
}

type partitioning struct {
	Type         string `json:"type"`
	Field        string `json:"field"`
	ExpirationMs string `json:"expirationMs,omitempty"`
}

type clustering struct {
	Fields []string `json:"fields"`
}

type viewDefinition struct {
	Query        string `json:"query"`
	UseLegacySQL bool   `json:"useLegacySql"`
}

type schema struct {
	Fields []column `json:"fields"`
}

// standing is a table or a view that has a name in the dataset, or is to have it:
// https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables#table
type standing struct {
	Reference      tableReference  `json:"tableReference"`
	Etag           string          `json:"etag,omitempty"`
	Type           string          `json:"type,omitempty"`
	Location       string          `json:"location,omitempty"`
	Description    string          `json:"description,omitempty"`
	ExpirationTime string          `json:"expirationTime,omitempty"`
	Schema         *schema         `json:"schema,omitempty"`
	Partitioning   *partitioning   `json:"timePartitioning,omitempty"`
	Clustering     *clustering     `json:"clustering,omitempty"`
	View           *viewDefinition `json:"view,omitempty"`
}

func (s *standing) mark() warehousemark.Mark { return warehousemark.Of(s.Description) }

func (s *standing) columns() []column {
	if s.Schema == nil {
		return nil
	}
	return s.Schema.Fields
}

// tableOf and viewOf tell whether it is one that the feed made.
func (s *standing) tableOf(feed string) bool {
	return s.mark().Feed == feed && s.mark().View == "" && s.Type == "TABLE"
}

func (s *standing) viewOf(feed string) bool {
	return s.mark().Feed == feed && s.mark().View != "" && s.Type == "VIEW"
}

// look returns nil when nothing has the name. A lost right is another answer:
// https://docs.cloud.google.com/bigquery/docs/error-messages#accessDenied
func (s *session) look(ctx context.Context, name string) (*standing, error) {
	found := new(standing)
	err := s.call(ctx, http.MethodGet, s.tablePath(name), nil, found)
	if missing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return found, s.placed(found)
}

// placed refuses a table in another location than the account's. A job there would only say that the dataset is
// missing: https://docs.cloud.google.com/bigquery/docs/locations#specify_locations
func (s *session) placed(found *standing) error {
	if found.Location != "" && !strings.EqualFold(found.Location, s.location) {
		return &refusedError{issue: wrongSetting(locationSetting)}
	}
	return nil
}

// list finds the names of tables that begin with one of prefixes.
func (s *session) list(ctx context.Context, prefixes ...string) ([]string, error) {
	var names []string
	query := url.Values{"maxResults": {"1000"}}
	for {
		// A dataset without tables has no list of them, only its kind.
		var page struct {
			Kind   string `json:"kind"`
			Tables []struct {
				Reference tableReference `json:"tableReference"`
			} `json:"tables"`
			Next string `json:"nextPageToken"`
		}
		if err := s.call(ctx, http.MethodGet, s.datasetPath()+"/tables?"+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, table := range page.Tables {
			name := table.Reference.TableID
			if slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
				names = append(names, name)
			}
		}
		if page.Next == "" {
			return names, nil
		}
		query.Set("pageToken", page.Next)
	}
}

// tableFor describes a table that is not there yet. `events` is in parts by the month: a table by the day could
// pass the limits of 10,000 partitions, and of 4,000 that one job changes.
// https://docs.cloud.google.com/bigquery/docs/partitioned-tables
func (s *session) tableFor(name string, table *v1.WarehouseTable, mark warehousemark.Mark, text string) *standing {
	made := &standing{
		Reference: s.reference(name), Description: mark.Comment(text), Schema: &schema{columnsOf(table)},
		Clustering: &clustering{[]string{table.GetKeyColumn()}},
	}
	if partitioned(table) {
		made.Partitioning, made.Clustering = &partitioning{Type: "MONTH", Field: timeColumn}, &clustering{[]string{actionColumn, timeColumn}}
	}
	return made
}

func partitioned(table *v1.WarehouseTable) bool { return table.GetName() == eventsTable }

// A dataset can have a default expiry, which would delete the rows of the feed. A table that has one of its own when
// it is made does not take it over: https://docs.cloud.google.com/bigquery/docs/managing-tables#updating_a_tables_expiration_time
// None cannot be asked for at that moment, and a change after it can fail. So it is one of a thousand years.
var lastDay = time.Date(2999, time.December, 31, 0, 0, 0, 0, time.UTC)

const partitionDays = 365_000

var longestPartition = strconv.Itoa(partitionDays * 24 * 60 * 60 * 1000)

// defaults tells whether the dataset has a default expiry.
func (s *session) defaults(ctx context.Context) (bool, error) {
	var dataset datasetResource
	if err := s.call(ctx, http.MethodGet, s.datasetPath(), nil, &dataset); err != nil {
		return false, err
	}
	return dataset.expires(), nil
}

type datasetResource struct {
	Location      string `json:"location" exchange:"required"`
	TablesFor     string `json:"defaultTableExpirationMs"`
	PartitionsFor string `json:"defaultPartitionExpirationMs"`
}

func (d datasetResource) expires() bool { return d.TablesFor != "" || d.PartitionsFor != "" }

// make makes a table or a view. One without an expiry is to stay.
func (s *session) make(ctx context.Context, wanted *standing) (*standing, error) {
	if wanted.ExpirationTime == "" {
		expires, err := s.defaults(ctx)
		if err != nil {
			return nil, err
		}
		if expires {
			wanted.ExpirationTime = expiry(lastDay)
			if wanted.Partitioning != nil {
				wanted.Partitioning.ExpirationMs = longestPartition
			}
		}
	}
	made := new(standing)
	if err := s.call(ctx, http.MethodPost, s.datasetPath()+"/tables", wanted, made); err != nil {
		return nil, err
	}
	return made, s.placed(made)
}

// copy makes a table of another one, with its columns, partitions, clusters and rows, for nothing:
// https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language#create_table_copy
func (s *session) copy(ctx context.Context, name, from string, mark warehousemark.Mark, text string, partitioned bool) error {
	expires, err := s.defaults(ctx)
	if err != nil {
		return err
	}
	options := "description = " + literal(mark.Comment(text))
	if expires {
		options += ", expiration_timestamp = " + moment(lastDay)
		if partitioned {
			options += ", partition_expiration_days = " + strconv.Itoa(partitionDays)
		}
	}
	_, err = s.query(ctx, s.inTime(ctx)+";\nCREATE TABLE "+s.name(name)+" COPY "+s.name(from)+" OPTIONS ("+options+");")
	return err
}

// addColumns changes no row, and does nothing to a column that is there.
func (s *session) addColumns(ctx context.Context, name string, columns []column) error {
	if len(columns) == 0 {
		return nil
	}
	added := make([]string, len(columns))
	for i, column := range columns {
		added[i] = "ADD COLUMN IF NOT EXISTS " + identifier(column.Name) + " " + column.sql()
	}
	_, err := s.query(ctx, "ALTER TABLE "+s.name(name)+" "+strings.Join(added, ", "))
	return err
}

// patch changes what is named in changes of a table that is still as it was seen:
// https://docs.cloud.google.com/bigquery/docs/api-performance#etag
func (s *session) patch(ctx context.Context, seen *standing, changes map[string]any) error {
	return patiently(ctx, func() error {
		_, err := s.send(ctx, http.MethodPatch, s.at(apiURL, s.tablePath(seen.Reference.TableID)), map[string]string{"If-Match": seen.Etag}, changes, nil)
		// Google has this reason for an etag too.
		if failed := refused(err); failed != nil && failed.reason == "preconditionFailed" {
			failed.issue.Kind = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		}
		return err
	})
}

// describe writes a mark on a table that has the one expected.
func (s *session) describe(ctx context.Context, name string, expected, mark warehousemark.Mark, text string) error {
	seen, err := s.look(ctx, name)
	if err != nil {
		return err
	}
	if seen == nil || seen.mark() != expected {
		return &refusedError{issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	}
	return s.patch(ctx, seen, map[string]any{"description": mark.Comment(text)})
}

func (s *session) drop(ctx context.Context, name string) error {
	if err := s.call(ctx, http.MethodDelete, s.tablePath(name), nil, nil); err != nil && !missing(err) {
		return err
	}
	return nil
}

// dropAfter drops tables whatever became of the call. What is left expires, or the next call drops it.
func (s *session) dropAfter(ctx context.Context, names ...string) {
	after, cancel := s.after(ctx)
	defer cancel()
	_ = together(names, func(name string) error { return s.drop(after, name) })
}

func expiry(at time.Time) string { return strconv.FormatInt(at.UnixMilli(), 10) }
