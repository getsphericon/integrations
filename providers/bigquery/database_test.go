package bigquery_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/bigquery"
)

// database is an empty dataset, which the test asks past the adapter.
type database struct {
	t testing.TB
	// ask sends a request to the service and returns its answer.
	ask         func(method, path string, body any) (int, object)
	project     string
	name        string
	credentials map[string]string
	hold        func(table string) func()
	// google is nil for a real dataset.
	google *google
}

// newDatabase makes a dataset of the stand-in over the emulator.
func newDatabase(t testing.TB) *database {
	t.Helper()
	name := "feed_" + strings.ToLower(rand.Text())
	db := &database{t: t, project: project, name: name, google: newGoogle(t, newEmulator(t), name), credentials: credentials(t, name)}
	db.ask, db.hold = db.google.ask, db.google.hold
	t.Cleanup(func() {
		db.google.late.Wait()
		db.google.clear()
	})
	return db
}

// ask answers the test itself, who may do everything.
func (g *google) ask(method, path string, body any) (int, object) {
	table, about := strings.CutPrefix(path, datasetsPath+g.name+"/tables")
	if !about {
		answer, err := g.query(body.(object)["query"].(string))
		if err != nil {
			g.t.Error(err)
			return http.StatusBadRequest, nil
		}
		return http.StatusOK, answer
	}
	table, _, _ = strings.Cut(strings.TrimPrefix(table, "/"), "?")
	verb := map[string]string{http.MethodGet: "get", http.MethodPost: "create", http.MethodDelete: "delete", http.MethodPatch: "update"}[method]
	if table == "" && verb == "get" {
		verb = "list"
	}
	etag, _ := g.resource(table)["etag"].(string)
	encoded, err := json.Marshal(body)
	if err != nil {
		g.t.Error(err)
	}
	response := g.metadata(verb, table, etag, encoded)
	var answer object
	_ = json.NewDecoder(response.Body).Decode(&answer)
	return response.StatusCode, answer
}

func credentials(t testing.TB, dataset string) map[string]string {
	t.Helper()
	return map[string]string{"project": project, "dataset": dataset, "location": location, "serviceAccountKey": keyFile(t)}
}

func (g *google) hold(table string) func() {
	held := make(chan struct{})
	g.with(func() { g.held[table] = held })
	return func() {
		g.with(func() { delete(g.held, table) })
		close(held)
	}
}

func (db *database) must(method, path string, body any) object {
	db.t.Helper()
	status, answer := db.ask(method, "/bigquery/v2/projects/"+db.project+"/"+path, body)
	if status < 200 || status > 299 {
		db.t.Fatalf("%s %s answers %d %v", method, path, status, answer)
	}
	return answer
}

func (db *database) quoted(table string) string {
	return "`" + db.project + "." + db.name + "." + table + "`"
}

// query runs a statement and returns its rows, each with a value for every column.
func (db *database) query(statement string) []map[string]any {
	db.t.Helper()
	answer := db.must(http.MethodPost, "queries", object{
		"query": statement, "useLegacySql": false, "timeoutMs": 60_000, "location": db.credentials["location"],
		"formatOptions": object{"useInt64Timestamp": true},
	})
	if answer["jobComplete"] != true {
		db.t.Fatalf("the query is not done: %s", statement)
	}
	fields := fieldsOf(answer)
	list, _ := answer["rows"].([]any)
	for answer["pageToken"] != nil {
		reference := answer["jobReference"].(object)
		answer = db.must(http.MethodGet, "queries/"+reference["jobId"].(string)+"?"+url.Values{
			"location": {db.credentials["location"]}, "pageToken": {answer["pageToken"].(string)}, "formatOptions.useInt64Timestamp": {"true"},
		}.Encode(), nil)
		more, _ := answer["rows"].([]any)
		list = append(list, more...)
	}
	rows := make([]map[string]any, len(list))
	for i, row := range list {
		rows[i] = map[string]any{}
		for j, cell := range row.(object)["f"].([]any) {
			rows[i][fields[j]["name"].(string)] = db.value(fields[j], cell.(object)["v"])
		}
	}
	return rows
}

func (db *database) value(field object, value any) any {
	kind := field["type"].(string)
	if field["mode"] == "REPEATED" {
		items, _ := value.([]any)
		if kind == "INTEGER" {
			numbers := make([]int64, len(items))
			for i, item := range items {
				numbers[i] = db.scalar(kind, item.(object)["v"]).(int64)
			}
			return numbers
		}
		objects := make([]json.RawMessage, len(items))
		for i, item := range items {
			objects[i] = db.scalar(kind, item.(object)["v"]).(json.RawMessage)
		}
		return objects
	}
	if value == nil {
		return nil
	}
	return db.scalar(kind, value)
}

func (db *database) scalar(kind string, value any) any {
	db.t.Helper()
	text, _ := value.(string)
	var read any
	var err error
	switch kind {
	case "INTEGER":
		read, err = strconv.ParseInt(text, 10, 64)
	case "FLOAT":
		read, err = strconv.ParseFloat(text, 64)
	case "BOOLEAN":
		read, err = strconv.ParseBool(text)
	case "TIMESTAMP":
		// The emulator writes seconds with a fraction, BigQuery the microseconds it was asked for.
		whole, fraction, seconds := strings.Cut(text, ".")
		var number int64
		number, err = strconv.ParseInt(whole+fraction, 10, 64)
		if seconds && len(fraction) != 6 {
			db.t.Fatalf("a time as %s", text)
		}
		read = time.UnixMicro(number).UTC()
	case "DATE":
		read, err = time.Parse(time.DateOnly, text)
	case "JSON":
		read = json.RawMessage(text)
	case "BYTES":
		read, err = base64.StdEncoding.DecodeString(text)
	default:
		read = text
	}
	if err != nil {
		db.t.Fatal(err)
	}
	return read
}

func (db *database) table(name string) object {
	db.t.Helper()
	return db.must(http.MethodGet, "datasets/"+db.name+"/tables/"+name, nil)
}

// change does what a customer does to a table of the feed.
func (db *database) change(name string, properties object) {
	db.t.Helper()
	db.must(http.MethodPatch, "datasets/"+db.name+"/tables/"+name, properties)
}

// Connection is a load's target without a feed and a table.
func (db *database) Connection() *v1.WarehouseTableTarget {
	return &v1.WarehouseTableTarget{ProviderId: bigquery.ID, SettingsVersion: bigquery.SettingsVersion, Credentials: maps.Clone(db.credentials)}
}

func (db *database) Tables() []string {
	db.t.Helper()
	list, _ := db.must(http.MethodGet, "datasets/"+db.name+"/tables?maxResults=1000", nil)["tables"].([]any)
	names := []string{}
	for _, table := range list {
		names = append(names, table.(object)["tableReference"].(object)["tableId"].(string))
	}
	slices.Sort(names)
	return names
}

func (db *database) Rows(table string) []map[string]any {
	db.t.Helper()
	if !slices.Contains(db.Tables(), table) {
		return nil
	}
	return db.query("SELECT * FROM " + db.quoted(table) + " ORDER BY id")
}

func (db *database) MakeTable(name string) {
	db.t.Helper()
	db.must(http.MethodPost, "datasets/"+db.name+"/tables", object{
		"tableReference": object{"projectId": db.project, "datasetId": db.name, "tableId": name},
		"schema":         object{"fields": []object{{"name": "id", "type": "INTEGER"}}},
	})
	db.query("INSERT INTO " + db.quoted(name) + " (id) VALUES (7)")
}

func (db *database) MakeView(name, table string) {
	db.t.Helper()
	db.must(http.MethodPost, "datasets/"+db.name+"/tables", object{
		"tableReference": object{"projectId": db.project, "datasetId": db.name, "tableId": name},
		"view":           object{"query": "SELECT id FROM " + db.quoted(table), "useLegacySql": false},
	})
}

func (db *database) Drop(table string) {
	db.t.Helper()
	db.must(http.MethodDelete, "datasets/"+db.name+"/tables/"+table, nil)
}

func (db *database) Hold(table string) func() { return db.hold(table) }
