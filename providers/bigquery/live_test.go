//go:build live

package bigquery_test

import (
	"bytes"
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

// TestLive runs against Google. The README says what it needs and what it costs.
func TestLive(t *testing.T) {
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
	db := live.database(t)
	described := db.must(http.MethodGet, "datasets/"+live.name, nil)
	live.credentials["location"] = described["location"].(string)
	db = live.database(t)
	// All that is in the dataset is dropped after each check, so nothing of anybody else may be there.
	if tables := db.Tables(); len(tables) != 0 {
		t.Fatalf("the dataset has to be empty, and holds %v", tables)
	}
	client := http.DefaultClient
	t.Run("the contract", func(t *testing.T) {
		integrationstest.WarehouseSuite(t, bigquery.New(client), func(t testing.TB) integrationstest.TestedDatabase { return live.empty(t) })
	})
	executor := registry(t, client)
	for name, run := range map[string]func(*testing.T, integrations.Executor, *database){
		"every value":                    takesEveryValue,
		"a property of any value":        readsAPropertyOfAnyValue,
		"a large load":                   takesALargeLoad,
		"tables that stay":               makesTablesThatStay,
		"what a customer put on a table": keepsWhatACustomerPutOnATable,
		"the months of the rows alone":   live.readsTheMonthsOfItsRows,
		"a row access policy":            live.refusesARowAccessPolicy,
	} {
		t.Run(name, func(t *testing.T) { run(t, executor, live.empty(t)) })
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

// hold has a transaction of its own change the table, and end only on release:
// https://docs.cloud.google.com/bigquery/docs/sessions
func (l *liveDataset) hold(t testing.TB, db *database, table string) func() {
	t.Helper()
	ask := func(body object) object {
		t.Helper()
		body["useLegacySql"], body["location"], body["timeoutMs"] = false, l.credentials["location"], 60_000
		return db.must(http.MethodPost, "queries", body)
	}
	begun := ask(object{"query": "BEGIN TRANSACTION", "createSession": true})
	id := begun["sessionInfo"].(object)["sessionId"]
	within := []object{{"key": "session_id", "value": id}}
	condition := "FALSE"
	if table == "events" {
		condition = "occurred_at < TIMESTAMP '1970-01-01 00:00:00+00' AND FALSE"
	}
	ask(object{"query": "DELETE FROM " + db.quoted(table) + " WHERE " + condition, "connectionProperties": within})
	return func() {
		ask(object{"query": "ROLLBACK TRANSACTION", "connectionProperties": within})
		ask(object{"query": "CALL BQ.ABORT_SESSION()", "connectionProperties": within})
	}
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

// readsTheMonthsOfItsRows measures what Google bills, which nothing else can show.
func (l *liveDataset) readsTheMonthsOfItsRows(t *testing.T, _ integrations.Executor, db *database) {
	jobs := &jobsOf{}
	executor := registry(t, &http.Client{Transport: jobs})
	const months, each = 12, 2000
	var rows []*v1.WarehouseRow
	for month := range months {
		for i := range each {
			rows = append(rows, event(int64(month*each+i+1), 5, at(morning.AddDate(0, -month, 0))))
		}
	}
	send(t, executor, db.target("events"), nil, rows...)
	jobs.names = nil
	send(t, executor, db.target("events"), nil, event(1, 6, nil), event(months*each+1, 5, nil))
	processed, seen := int64(0), 0
	for _, name := range jobs.names {
		// Whoever began a job may look at it.
		status, job := db.ask(http.MethodGet, "/bigquery/v2/projects/"+l.project+"/jobs/"+name+"?location="+url.QueryEscape(l.credentials["location"]), nil)
		if status != http.StatusOK {
			t.Fatalf("the job %s: %d %v", name, status, job)
		}
		read, err := strconv.ParseInt(fmt.Sprint(job["statistics"].(object)["totalBytesProcessed"]), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		processed, seen = processed+read, seen+1
	}
	// An id, a version and a time are 24 bytes.
	whole := int64(months * each * 24)
	t.Logf("%d jobs of a load of 2 rows read %d bytes, and those columns of the whole table are %d", seen, processed, whole)
	if seen == 0 || processed >= whole/2 {
		t.Error("a load reads more than the months of its rows")
	}
}

func (l *liveDataset) refusesARowAccessPolicy(t *testing.T, executor integrations.Executor, db *database) {
	path := "/bigquery/v2/projects/" + l.project + "/queries"
	policy := func(db *database) (int, object) {
		return db.ask(http.MethodPost, path, object{
			"query":        "CREATE ROW ACCESS POLICY example ON " + db.quoted("events") + " GRANT TO ('serviceAccount:" + l.email + "') FILTER USING (TRUE)",
			"useLegacySql": false, "location": l.credentials["location"], "timeoutMs": 60_000,
		})
	}
	takesOnlyRemovals(t, executor, db, func(db *database) {
		status, answer := policy(db)
		if status == http.StatusForbidden {
			t.Skip("the service account needs roles/bigquery.dataOwner on the dataset for this check alone")
		}
		if status != http.StatusOK {
			t.Fatalf("the policy: %d %v", status, answer)
		}
		if tables := db.Tables(); !slices.Contains(tables, "events") {
			t.Fatalf("there are %v", tables)
		}
	})
}
