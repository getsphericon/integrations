//go:build live

package bigquery_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bigquery"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"
)

// liveDataset is the real dataset of the run. It asks with the feed's own service account, past the adapter.
type liveDataset struct {
	client        *http.Client
	project, name string
	credentials   map[string]string
	email         string

	mu    sync.Mutex
	token string
	until time.Time
}

// openLive signs in and finds the dataset empty: all that is in it is dropped after each check, so nothing of anybody
// else may be there.
func openLive(t *testing.T) *liveDataset {
	t.Helper()
	path, dataset := os.Getenv("BIGQUERY_LIVE_KEY_FILE"), os.Getenv("BIGQUERY_LIVE_DATASET")
	at := strings.LastIndex(dataset, ".")
	if path == "" || at < 0 {
		t.Skip("set BIGQUERY_LIVE_KEY_FILE to a key file and BIGQUERY_LIVE_DATASET to project.dataset for the live test")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	live := &liveDataset{client: &http.Client{Timeout: 3 * time.Minute}, project: dataset[:at], name: dataset[at+1:]}
	live.credentials = map[string]string{"project": live.project, "dataset": live.name, "serviceAccountKey": string(key)}
	described := live.database(t).must(http.MethodGet, "datasets/"+live.name, nil)
	live.credentials["location"] = described["location"].(string)
	if tables := live.database(t).Tables(); len(tables) != 0 {
		t.Fatalf("the dataset has to be empty, and holds %v", tables)
	}
	return live
}

// TestLiveQuick asks Google in a few minutes for what the adapter stands on. It goes on after a failure, and says what it
// found. The README says what it needs.
func TestLiveQuick(t *testing.T) {
	live := openLive(t)
	for _, probe := range []struct {
		name string
		run  func(*testing.T, *database)
	}{
		{"a script after its time", live.endsAfterItsTime},
		{"two transactions at once", live.refusesASecondTransaction},
		{"a transaction that another one overtook", live.refusesAnOvertakenTransaction},
		{"a row access policy", live.saysThatItMetAPolicy},
		{"an upload", live.namesAnUpload},
		{"an expiry", live.takesALongExpiry},
		{"a cancelled job", live.cancels},
		{"a right that is missing", live.deniesAForeignTable},
		{"the check", live.checksInTime},
	} {
		t.Run(probe.name, func(t *testing.T) { probe.run(t, live.empty(t)) })
	}
}

// TestLiveWhole runs everything that the adapter promises against Google.
func TestLiveWhole(t *testing.T) {
	live := openLive(t)
	client := http.DefaultClient
	t.Run("the contract", func(t *testing.T) {
		integrationstest.WarehouseSuite(t, bigquery.New(client), func(t testing.TB) integrationstest.TestedDatabase { return live.empty(t) })
	})
	executor := registry(t, client)
	for _, promise := range []struct {
		name string
		run  func(*testing.T, integrations.Executor, *database)
	}{
		{"every value", takesEveryValue},
		{"a property of any value", readsAPropertyOfAnyValue},
		{"a large load", takesALargeLoad},
		{"tables that stay", makesTablesThatStay},
		{"what a customer put on a table", keepsWhatACustomerPutOnATable},
		{"the grants of a table", live.keepsGrants},
		{"a row access policy", live.refusesARowAccessPolicy},
		{"the check beside all tables", live.checksBesideAllTables},
		{"what is billed", live.isBilled},
	} {
		t.Run(promise.name, func(t *testing.T) { promise.run(t, executor, live.empty(t)) })
	}
}

func (l *liveDataset) database(t testing.TB) *database {
	db := &database{t: t, project: l.project, name: l.name, credentials: l.credentials}
	db.ask = func(method, path string, body any) (int, object) { return l.ask(t, method, path, body) }
	db.hold = func(table string) func() { return l.hold(t, db, table) }
	return db
}

// empty is the dataset, which is empty again when the test ends.
func (l *liveDataset) empty(t testing.TB) *database {
	db := l.database(t)
	t.Cleanup(func() {
		for _, name := range db.Tables() {
			if status, answer := db.ask(http.MethodDelete, "/bigquery/v2/projects/"+l.project+"/datasets/"+l.name+"/tables/"+name, nil); status != http.StatusNoContent && status != http.StatusNotFound {
				t.Errorf("%s stays: %d %v", name, status, answer)
			}
		}
	})
	return db
}

func (l *liveDataset) signIn(t testing.TB) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.until) {
		return l.token
	}
	var file struct {
		Email string `json:"client_email"`
		Key   string `json:"private_key"`
		KeyID string `json:"private_key_id"`
	}
	if err := json.Unmarshal([]byte(l.credentials["serviceAccountKey"]), &file); err != nil {
		t.Fatal("the key file is no JSON")
	}
	private, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(file.Key))
	if err != nil {
		t.Fatal("the key file has no private key")
	}
	now := time.Now()
	statement := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": file.Email, "scope": "https://www.googleapis.com/auth/bigquery", "aud": tokenAddress, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	statement.Header["kid"] = file.KeyID
	signed, err := statement.SignedString(private)
	if err != nil {
		t.Fatal(err)
	}
	response, err := l.client.PostForm(tokenAddress, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		Token string `json:"access_token"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil || answer.Token == "" {
		t.Fatalf("Google gives no token: %s", response.Status)
	}
	l.token, l.until, l.email = answer.Token, now.Add(50*time.Minute), file.Email
	return l.token
}

// ask sends a request, and again when Google was busy.
func (l *liveDataset) ask(t testing.TB, method, path string, body any) (int, object) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	for try := 1; ; try++ {
		// A cleanup asks too, when the context of the test is over.
		request, err := http.NewRequest(method, "https://bigquery.googleapis.com"+path, bytes.NewReader(encoded)) //nolint:noctx // see above
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+l.signIn(t))
		request.Header.Set("Content-Type", "application/json")
		response, err := l.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode >= 500 && try < 5 {
			time.Sleep(time.Duration(try) * 2 * time.Second)
			continue
		}
		var answer object
		_ = json.Unmarshal(content, &answer)
		return response.StatusCode, answer
	}
}

// job runs a query as a job of its own, which ends by itself after a time, and returns what became of it.
func (l *liveDataset) job(t testing.TB, db *database, query string) object {
	t.Helper()
	id := l.begin(t, db, query)
	return l.ended(t, db, id)
}

const longestLiveJob = 5 * time.Minute

func (l *liveDataset) begin(t testing.TB, db *database, query string) string {
	t.Helper()
	id := "warehouse_feed_live_" + rand.Text()
	db.must(http.MethodPost, "jobs", object{
		"jobReference": object{"projectId": l.project, "jobId": id, "location": l.credentials["location"]},
		"configuration": object{
			"jobTimeoutMs": strconv.FormatInt(longestLiveJob.Milliseconds(), 10), "query": object{"query": query, "useLegacySql": false, "useQueryCache": false},
		},
	})
	return id
}

func (l *liveDataset) look(db *database, id string) object {
	return db.must(http.MethodGet, "jobs/"+id+"?location="+url.QueryEscape(l.credentials["location"]), nil)
}

func (l *liveDataset) ended(t testing.TB, db *database, id string) object {
	t.Helper()
	for begun := time.Now(); time.Since(begun) < longestLiveJob+time.Minute; time.Sleep(300 * time.Millisecond) {
		if job := l.look(db, id); job["status"].(object)["state"] == "DONE" {
			return job
		}
	}
	t.Fatalf("the job %s does not end", id)
	return nil
}

func (l *liveDataset) cancel(t testing.TB, db *database, id string) object {
	t.Helper()
	db.must(http.MethodPost, "jobs/"+id+"/cancel?location="+url.QueryEscape(l.credentials["location"]), nil)
	return l.ended(t, db, id)
}

// failure is the reason and the text of a job that failed, both empty for one that did not.
func failure(job object) (reason, message string) {
	failed, _ := job["status"].(object)["errorResult"].(object)
	reason, _ = failed["reason"].(string)
	message, _ = failed["message"].(string)
	return reason, message
}

// holding is a transaction that keeps a table until it is cancelled. A run that is killed leaves no lock for longer than
// a job may last. A session would keep it for a day: https://docs.cloud.google.com/bigquery/docs/sessions-intro
func holding(db *database, table string) string {
	condition := "FALSE"
	if table == "events" {
		condition = "occurred_at < TIMESTAMP '1970-01-01 00:00:00+00' AND FALSE"
	}
	return "BEGIN TRANSACTION; DELETE FROM " + db.quoted(table) + " WHERE " + condition + "; LOOP SELECT 1; END LOOP;"
}

func (l *liveDataset) hold(t testing.TB, db *database, table string) func() {
	t.Helper()
	id := l.begin(t, db, holding(db, table))
	for {
		job := l.look(db, id)
		if job["status"].(object)["state"] == "DONE" {
			reason, message := failure(job)
			t.Fatalf("the table is not held: %s %s", reason, message)
		}
		// The first two are BEGIN and DELETE.
		if children, _ := strconv.Atoi(fmt.Sprint(job["statistics"].(object)["numChildJobs"])); children > 2 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	return func() { l.cancel(t, db, id) }
}

// small is a table of the test's own with the rows 1 and 2.
func small(db *database) string {
	name := db.quoted("small")
	db.query("CREATE TABLE " + name + " (id INT64)")
	db.query("INSERT INTO " + name + " (id) VALUES (1), (2)")
	return name
}

func (db *database) count(name string) int64 {
	return db.query("SELECT COUNT(*) AS n FROM " + name)[0]["n"].(int64)
}

// inTime is the statement with which the adapter's scripts end themselves.
func inTime(until string) string {
	return "SELECT IF(CURRENT_TIMESTAMP() < TIMESTAMP '" + until + "', 0, ERROR('the call that sent this is over'))"
}

const (
	pastTime   = "2001-01-01 00:00:00.000000+00"
	futureTime = "2101-01-01 00:00:00.000000+00"
)

func (l *liveDataset) endsAfterItsTime(t *testing.T, db *database) {
	name := small(db)
	for _, c := range []struct {
		script string
		rows   int64
		fails  bool
	}{
		{"BEGIN TRANSACTION; " + inTime(futureTime) + "; DELETE FROM " + name + " WHERE id = 1; COMMIT TRANSACTION;", 1, false},
		{"BEGIN TRANSACTION; " + inTime(pastTime) + "; DELETE FROM " + name + " WHERE TRUE; COMMIT TRANSACTION;", 1, true},
		// An error takes back what was done before it.
		{"BEGIN TRANSACTION; TRUNCATE TABLE " + name + "; INSERT INTO " + name + " (id) VALUES (3), (4); " + inTime(pastTime) + "; COMMIT TRANSACTION;", 1, true},
		{inTime(pastTime) + "; CREATE TABLE " + db.quoted("late") + " COPY " + name + ";", 1, true},
	} {
		reason, message := failure(l.job(t, db, c.script))
		t.Logf("%s\n-> %q %q", c.script, reason, message)
		if got := db.count(name); (reason != "") != c.fails || got != c.rows || c.fails && !strings.Contains(message, "the call that sent this is over") {
			t.Errorf("%d rows, want %d", got, c.rows)
		}
	}
	if slices.Contains(db.Tables(), "late") {
		t.Error("a late script made a table")
	}
	reason, message := failure(l.job(t, db, "BEGIN TRANSACTION; ASSERT TRUE; COMMIT TRANSACTION;"))
	t.Logf("for the record, ASSERT in a transaction: %q %q", reason, message)
}

func (l *liveDataset) refusesASecondTransaction(t *testing.T, db *database) {
	name := small(db)
	release := l.hold(t, db, "small")
	begun := time.Now()
	reason, message := failure(l.job(t, db, "BEGIN TRANSACTION; DELETE FROM "+name+" WHERE id = 1; COMMIT TRANSACTION;"))
	t.Logf("a transaction beside another one, after %s: %q %q", time.Since(begun).Round(time.Second), reason, message)
	if !strings.Contains(strings.ToLower(message), "concurrent") {
		t.Error("it is not refused for the other one")
	}
	begun = time.Now()
	release()
	if reason, message := failure(l.job(t, db, "BEGIN TRANSACTION; DELETE FROM "+name+" WHERE id = 1; COMMIT TRANSACTION;")); reason != "" {
		t.Logf("right after the other one ended: %q %q", reason, message)
	}
	for db.count(name) != 1 && time.Since(begun) < 2*time.Minute {
		time.Sleep(2 * time.Second)
		l.job(t, db, "BEGIN TRANSACTION; DELETE FROM "+name+" WHERE id = 1; COMMIT TRANSACTION;")
	}
	t.Logf("the table was free %s after the other one was cancelled", time.Since(begun).Round(time.Second))
	if db.count(name) != 1 {
		t.Error("the table stays held")
	}
}

// A call that was lost can have begun its transaction in time, and come to its first change after the next call is done.
func (l *liveDataset) refusesAnOvertakenTransaction(t *testing.T, db *database) {
	name := small(db)
	id := l.begin(t, db, "DECLARE i INT64 DEFAULT 0; BEGIN TRANSACTION; "+inTime(futureTime)+"; WHILE i < 40 DO SELECT 1; SET i = i + 1; END WHILE; "+
		"DELETE FROM "+name+" WHERE id = 1; INSERT INTO "+name+" (id) VALUES (1); COMMIT TRANSACTION;")
	for children := 0; children < 4; time.Sleep(300 * time.Millisecond) {
		job := l.look(db, id)
		if reason, message := failure(job); reason != "" {
			t.Fatalf("the slow transaction ends too early: %q %q", reason, message)
		}
		children, _ = strconv.Atoi(fmt.Sprint(job["statistics"].(object)["numChildJobs"]))
	}
	if reason, message := failure(l.job(t, db, "BEGIN TRANSACTION; DELETE FROM "+name+" WHERE id = 1; COMMIT TRANSACTION;")); reason != "" {
		t.Fatalf("the quick transaction: %q %q", reason, message)
	}
	if l.look(db, id)["status"].(object)["state"] == "DONE" {
		t.Fatal("the slow transaction was not slow enough to tell")
	}
	reason, message := failure(l.ended(t, db, id))
	t.Logf("the overtaken transaction: %q %q", reason, message)
	if got := db.count(name); reason == "" || got != 1 {
		t.Errorf("the removed row is back: %d rows, want 1", got)
	}
}

func (l *liveDataset) saysThatItMetAPolicy(t *testing.T, db *database) {
	executor := registry(t, http.DefaultClient)
	send(t, executor, db.target("events"), nil, event(1, 5, nil))
	name := db.quoted("events")
	if !l.police(t, db) {
		return
	}
	for query, wanted := range map[string]bool{
		"SELECT COUNT(*) FROM " + name + " WHERE `occurred_at` < TIMESTAMP '1970-01-01 00:00:00.000000+00'": true,
		"SELECT COUNT(*) FROM " + name: false,
		"DELETE FROM " + name + " WHERE `occurred_at` < TIMESTAMP '1970-01-01 00:00:00.000000+00' AND FALSE": false,
	} {
		job := l.job(t, db, query)
		reason, message := failure(job)
		statistics, _ := job["statistics"].(object)["query"].(object)
		security, _ := job["statistics"].(object)["rowLevelSecurityStatistics"].(object)
		t.Logf("%s\n-> %q %q, rowLevelSecurityStatistics %v, billed %v", query, reason, message, security, statistics["totalBytesBilled"])
		if wanted && security["rowLevelSecurityApplied"] != true {
			t.Error("the adapter does not see the policy")
		}
	}
	db.query("DROP ALL ROW ACCESS POLICIES ON " + name)
}

// police puts a policy on the Events that lets the service account see all rows.
func (l *liveDataset) police(t *testing.T, db *database) bool {
	t.Helper()
	status, answer := db.ask(http.MethodPost, "/bigquery/v2/projects/"+l.project+"/queries", object{
		"query":        "CREATE ROW ACCESS POLICY example ON " + db.quoted("events") + " GRANT TO ('serviceAccount:" + l.email + "') FILTER USING (TRUE)",
		"useLegacySql": false, "location": l.credentials["location"], "timeoutMs": 60_000,
	})
	if status == http.StatusForbidden {
		t.Skip("NOT FOUND OUT: this needs roles/bigquery.dataOwner on the dataset")
	}
	if status != http.StatusOK {
		t.Fatalf("the policy: %d %v", status, answer)
	}
	return true
}

func (l *liveDataset) namesAnUpload(t *testing.T, db *database) {
	encoded, err := json.Marshal(object{
		"jobReference": object{"projectId": l.project, "jobId": "warehouse_feed_live_" + rand.Text(), "location": l.credentials["location"]},
		"configuration": object{"load": object{
			"destinationTable": object{"projectId": l.project, "datasetId": l.name, "tableId": "small"}, "sourceFormat": "NEWLINE_DELIMITED_JSON", "createDisposition": "CREATE_NEVER",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://bigquery.googleapis.com/upload/bigquery/v2/projects/"+l.project+"/jobs?uploadType=resumable", bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+l.signIn(t))
	request.Header.Set("Content-Type", "application/json")
	response, err := l.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	at, err := response.Location()
	if err != nil {
		t.Fatalf("no Location: %s %v", response.Status, err)
	}
	t.Logf("an upload goes to %s://%s%s", at.Scheme, at.Host, at.Path)
	if at.Scheme != "https" || at.Host != "bigquery.googleapis.com" && at.Host != "www.googleapis.com" {
		t.Error("the adapter refuses this host")
	}
	// And the adapter itself, with digits that JSON does not keep.
	const large = 9007199254740993
	send(t, registry(t, http.DefaultClient), db.target("tags"), nil, &v1.WarehouseRow{Row: &v1.WarehouseRow_Tag{Tag: &v1.WarehouseTag{Id: large, Version: 1, Name: "example"}}})
	db.ids(t, "tags", large)
}

// The adapter gives a table a time far away where the dataset has a default expiry.
func (l *liveDataset) takesALongExpiry(t *testing.T, db *database) {
	const until, partitions = "32503593600000", "31536000000000"
	made := db.must(http.MethodPost, "datasets/"+l.name+"/tables", object{
		"tableReference": object{"projectId": l.project, "datasetId": l.name, "tableId": "long"}, "expirationTime": until,
		"schema":           object{"fields": []object{{"name": "id", "type": "INTEGER"}, {"name": "at", "type": "TIMESTAMP"}}},
		"timePartitioning": object{"type": "MONTH", "field": "at", "expirationMs": partitions},
	})
	t.Logf("a table until %v with partitions of %v", made["expirationTime"], made["timePartitioning"])
	if made["expirationTime"] != until || made["timePartitioning"].(object)["expirationMs"] != partitions {
		t.Error("the table has another expiry than was asked for")
	}
	reason, message := failure(l.job(t, db, "CREATE TABLE "+db.quoted("copied")+" COPY "+db.quoted("long")+
		" OPTIONS (description = 'example', expiration_timestamp = TIMESTAMP '2999-12-31 00:00:00.000000+00', partition_expiration_days = 365000)"))
	if reason != "" {
		t.Fatalf("the copy: %q %q", reason, message)
	}
	copied := db.table("copied")
	t.Logf("its copy until %v with partitions of %v", copied["expirationTime"], copied["timePartitioning"])
	if copied["expirationTime"] != until || copied["timePartitioning"].(object)["expirationMs"] != partitions || copied["description"] != "example" {
		t.Error("the copy has other options than were asked for")
	}
}

func (l *liveDataset) cancels(t *testing.T, db *database) {
	name := small(db)
	id := l.begin(t, db, holding(db, "small"))
	time.Sleep(5 * time.Second)
	begun := time.Now()
	reason, message := failure(l.cancel(t, db, id))
	t.Logf("a job ends %s after it was cancelled: %q %q", time.Since(begun).Round(time.Second), reason, message)
	if reason != "stopped" || db.count(name) != 2 {
		t.Error("the cancelled job is not taken back")
	}
}

// deniesAForeignTable shows how Google refuses who lacks a right. One key cannot lose its own roles, but it has none on
// Google's public tables. They lie in the US, and a dataset elsewhere gets another answer.
func (l *liveDataset) deniesAForeignTable(t *testing.T, db *database) {
	const public = "/bigquery/v2/projects/bigquery-public-data/datasets/samples/tables"
	status, answer := db.ask(http.MethodPost, public, object{
		"tableReference": object{"projectId": "bigquery-public-data", "datasetId": "samples", "tableId": "example"}, "schema": object{"fields": []object{{"name": "id", "type": "INTEGER"}}},
	})
	t.Logf("a table made there: %d %v", status, answer["error"])
	if status != http.StatusForbidden || !strings.Contains(fmt.Sprint(answer["error"]), "accessDenied") {
		t.Error("the adapter does not take this for a missing role")
	}
	status, answer = db.ask(http.MethodGet, public+"/example_that_is_not_there", nil)
	t.Logf("a table that is not there: %d %v", status, answer["error"])
	if status != http.StatusNotFound && status != http.StatusForbidden {
		t.Error("the adapter reads this in another way")
	}
	if !strings.EqualFold(l.credentials["location"], "US") {
		t.Log("NOT FOUND OUT: how a query is refused, for which the dataset has to be in the US")
		return
	}
	id := "warehouse_feed_live_" + rand.Text()
	status, answer = db.ask(http.MethodPost, "/bigquery/v2/projects/"+l.project+"/jobs", object{
		"jobReference":  object{"projectId": l.project, "jobId": id, "location": "US"},
		"configuration": object{"query": object{"query": "DELETE FROM `bigquery-public-data.samples.shakespeare` WHERE FALSE", "useLegacySql": false}},
	})
	t.Logf("a DELETE there: %d %v %v", status, answer["error"], answer["status"])
	reason := fmt.Sprint(answer["error"])
	if status == http.StatusOK {
		reason, _ = failure(l.ended(t, db, id))
	}
	if !strings.Contains(reason, "accessDenied") {
		t.Errorf("the adapter does not take %q for a missing role", reason)
	}
}

const longestCheck = 20 * time.Second

func (l *liveDataset) checksInTime(t *testing.T, db *database) {
	begun := time.Now()
	got := checkFeed(t, registry(t, http.DefaultClient), l.credentials)
	took := time.Since(begun)
	t.Logf("the check beside %d tables takes %s and says %v", len(db.Tables()), took.Round(100*time.Millisecond), got)
	if got.GetIssue() != nil || took > longestCheck {
		t.Errorf("the check has to pass within %s", longestCheck)
	}
	for _, name := range db.Tables() {
		if strings.HasPrefix(name, "warehouse_check__") {
			t.Errorf("the check left %s", name)
		}
	}
}

func (l *liveDataset) checksBesideAllTables(t *testing.T, executor integrations.Executor, db *database) {
	for _, table := range integrations.WarehouseTables() {
		send(t, executor, db.target(table.GetName()), nil)
	}
	l.checksInTime(t, db)
}

// keepsGrants asks for a right that only an owner of the data has.
func (l *liveDataset) keepsGrants(t *testing.T, executor integrations.Executor, db *database) {
	target := db.target("events")
	target.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id"}}}
	send(t, executor, target, nil, event(1, 5, nil))
	at := func(name, action string) string {
		return "/bigquery/v2/projects/" + l.project + "/datasets/" + l.name + "/tables/" + name + ":" + action
	}
	policy := object{"bindings": []object{{"role": "roles/bigquery.dataViewer", "members": []string{"serviceAccount:" + l.email}}}}
	names := []string{"events", "message_clicked"}
	for _, name := range names {
		if status, answer := db.ask(http.MethodPost, at(name, "setIamPolicy"), object{"policy": policy}); status == http.StatusForbidden {
			t.Skip("NOT FOUND OUT: this needs roles/bigquery.dataOwner on the dataset")
		} else if status != http.StatusOK {
			t.Fatalf("the grant: %d %v", status, answer)
		}
	}
	full := db.beside(t, executor, "events", "reload-1", event(2, 5, nil))
	full.Views = []*v1.WarehouseView{{Name: "message_clicked", Action: "message.clicked", Columns: []string{"id", "contact_id"}}}
	swap(t, executor, full)
	db.ids(t, "message_clicked", 2)
	for _, name := range names {
		status, answer := db.ask(http.MethodPost, at(name, "getIamPolicy"), object{})
		t.Logf("%s after the swap: %d %v", name, status, answer["bindings"])
		if !strings.Contains(fmt.Sprint(answer["bindings"]), l.email) {
			t.Errorf("%s has lost its grant", name)
		}
	}
}

func (l *liveDataset) refusesARowAccessPolicy(t *testing.T, executor integrations.Executor, db *database) {
	takesOnlyRemovals(t, executor, db, func(db *database) { l.police(t, db) })
}

// jobsOf keeps the names of the query jobs that go through it.
type jobsOf struct {
	mu    sync.Mutex
	names []string
}

func (j *jobsOf) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/jobs") && !strings.HasPrefix(request.URL.Path, "/upload/") {
		body, err := io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			return nil, err
		}
		request = request.Clone(request.Context())
		request.Body = io.NopCloser(bytes.NewReader(body))
		var sent struct {
			JobReference struct{ JobID string }
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			return nil, err
		}
		j.mu.Lock()
		j.names = append(j.names, sent.JobReference.JobID)
		j.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(request)
}

// isBilled measures what Google bills for a pass, in tables large enough to stand out from the least of 10 MB for each
// table that a query names. The limits are the README's.
func (l *liveDataset) isBilled(t *testing.T, _ integrations.Executor, db *database) {
	jobs := &jobsOf{}
	executor := registry(t, &http.Client{Transport: jobs})
	const months, each, people = 12, 4000, 40_000
	long := strings.Repeat("example ", 125)
	var events, contacts []*v1.WarehouseRow
	for month := range months {
		for i := range each {
			row := event(int64(month*each+i+1), 5, at(morning.AddDate(0, -month, 0)))
			row.GetEvent().Properties, row.GetEvent().ContactId = `{"text":"`+long+`"}`, proto.Int64(int64(month*each+i+1))
			events = append(events, row)
		}
	}
	for i := range people {
		contacts = append(contacts, contact(int64(i+1), func(row *v1.WarehouseContact) { row.CustomFields = `{"text":"` + long + `"}` }))
	}
	send(t, executor, db.target("events"), nil, events...)
	send(t, executor, db.target("contacts"), nil, contacts...)
	size := map[string]float64{}
	for _, name := range []string{"events", "contacts"} {
		size[name], _ = strconv.ParseFloat(fmt.Sprint(db.table(name)["numBytes"]), 64)
		t.Logf("%s has %.0f MB", name, size[name]/1e6)
	}
	for _, c := range []struct {
		what, table string
		removals    []*v1.WarehouseRemoval
		rows        []*v1.WarehouseRow
		// atBest and atWorst are parts of the table.
		atBest, atWorst float64
	}{
		{"a new Contact", "contacts", nil, []*v1.WarehouseRow{contact(people+1, nil)}, 0, 1},
		{"a changed Contact", "contacts", nil, []*v1.WarehouseRow{contact(1, nil)}, 1, 1},
		{"a removed Contact", "contacts", []*v1.WarehouseRemoval{removeRow(2)}, nil, 1, 1},
		{"a new Event", "events", nil, []*v1.WarehouseRow{event(months*each+1, 5, nil)}, 0, 1. / months},
		{"a changed Event", "events", nil, []*v1.WarehouseRow{event(1, 6, nil)}, 1. / months, 1. / months},
		{"a removed Event", "events", []*v1.WarehouseRemoval{removeRow(2)}, nil, 1. / months, 1},
		{"the Events of a removed Contact", "events", []*v1.WarehouseRemoval{removeContact(3)}, nil, 1. / months, 1},
	} {
		jobs.names = nil
		send(t, executor, db.target(c.table), c.removals, c.rows...)
		processed, billed := 0.0, 0.0
		for _, name := range jobs.names {
			statistics, _ := l.look(db, name)["statistics"].(object)["query"].(object)
			read, _ := strconv.ParseFloat(fmt.Sprint(statistics["totalBytesProcessed"]), 64)
			paid, _ := strconv.ParseFloat(fmt.Sprint(statistics["totalBytesBilled"]), 64)
			processed, billed = processed+read, billed+paid
		}
		t.Logf("%s: %d queries read %.1f MB and are billed %.1f MB. The README has %.1f MB at best and %.1f MB at worst, and a few for the ids",
			c.what, len(jobs.names), processed/1e6, billed/1e6, c.atBest*size[c.table]/1e6, c.atWorst*size[c.table]/1e6)
		// A hundred bytes a row are more than the columns that are read to find one.
		if processed > c.atWorst*size[c.table]*1.1+100*people || len(jobs.names) == 0 {
			t.Errorf("%s reads more than the README says", c.what)
		}
	}
	// How long a swap of a large table takes follows from what a slot does in a second.
	full := db.beside(t, executor, "events", "reload-1", events...)
	jobs.names = nil
	swap(t, executor, full)
	for _, name := range jobs.names {
		statistics := l.look(db, name)["statistics"].(object)
		if slots, _ := strconv.ParseFloat(fmt.Sprint(statistics["totalSlotMs"]), 64); slots > 0 {
			t.Logf("a job of the swap takes %.0f slot seconds, which is %.1f MB for each. The README reckons with 5", slots/1000, size["events"]/1e3/slots)
		}
	}
}
