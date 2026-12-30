package bigquery_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	project  = "example"
	location = "EU"

	tokenAddress = "https://oauth2.googleapis.com/token"
	datasetsPath = "/bigquery/v2/projects/" + project + "/datasets/"
	jobsPath     = "/bigquery/v2/projects/" + project + "/jobs"
	uploadPath   = "/upload" + jobsPath
	emailOfFeed  = "feed@example.iam.gserviceaccount.com"
	keyIDOfFeed  = "example-key"
	tokenOfFeed  = "example-token"
)

// key is the one key of all tests, as making one takes a while.
var key = sync.OnceValue(func() *rsa.PrivateKey {
	made, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return made
})

func keyFile(t testing.TB) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key())
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": emailOfFeed, "private_key_id": keyIDOfFeed, "token_uri": "https://attacker.example.com/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(file)
}

type object = map[string]any

// google stands before the emulator at Google's addresses, and answers as Google's documentation says where the
// emulator does not. What it adds proves how the adapter takes such an answer, and nothing about BigQuery.
type google struct {
	t testing.TB
	// emulator is nil where nothing gets to a query.
	emulator *emulator
	// name is the one dataset there is.
	name string

	mu sync.Mutex
	// tables are the tables and the views of the dataset, as Google describes them, and rows is where the emulator
	// has the rows of each.
	tables map[string]object
	rows   map[string]string
	// lacks are the permissions that the service account does not have.
	lacks map[string]bool
	// policed are the tables with a row access policy, true when the service account may see all rows.
	policed map[string]bool
	// expires is the default expiry of the dataset's tables and partitions.
	expires bool
	sandbox bool
	// held are the tables that a job which changes them waits for, busy is how often one is refused for another.
	held map[string]chan struct{}
	busy int
	// answer replaces an answer when it gives one.
	answer func(*http.Request, []byte) *http.Response
	// after is called once a request was answered, and may lose the answer.
	after func(*http.Request, []byte) error

	jobs     map[string]*fakeJob
	uploads  map[string]*upload
	requests []string
	// uploadHost is the one that an upload is sent on to.
	uploadHost string
	queries    []string
	late       sync.WaitGroup
}

type fakeJob struct {
	done, cancelled chan struct{}
	failed          object
	rowSecurity     bool
}

type upload struct {
	job   object
	bytes bytes.Buffer
}

func newGoogle(t testing.TB, emulator *emulator, name string) *google {
	g := &google{
		t: t, emulator: emulator, name: name, tables: map[string]object{}, rows: map[string]string{}, lacks: map[string]bool{}, policed: map[string]bool{}, held: map[string]chan struct{}{},
		jobs: map[string]*fakeJob{}, uploads: map[string]*upload{}, uploadHost: "bigquery.googleapis.com",
	}
	t.Cleanup(g.late.Wait)
	return g
}

func (g *google) client() *http.Client { return &http.Client{Transport: g} }

func (g *google) with(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
}

// asked are the queries that were run, in order.
func (g *google) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.queries)
}

func reply(status int, body any) *http.Response {
	encoded, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}, "Date": {time.Now().UTC().Format(http.TimeFormat)}},
		Body: io.NopCloser(bytes.NewReader(encoded)),
	}
}

func refusal(status int, reason, message string) *http.Response {
	return reply(status, object{"error": object{"code": status, "message": message, "errors": []object{{"reason": reason, "message": message}}}})
}

func (g *google) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		if body, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
		_ = request.Body.Close()
	}
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.requests = append(g.requests, request.Method+" "+request.URL.Path)
	answer, after := g.answer, g.after
	g.mu.Unlock()
	var response *http.Response
	if answer != nil {
		response = answer(request, body)
	}
	if response == nil {
		response = g.serve(request, body)
	}
	if after != nil {
		if err := after(request, body); err != nil {
			return nil, err
		}
	}
	response.Request = request
	return response, nil
}

func (g *google) serve(request *http.Request, body []byte) *http.Response {
	if request.URL.String() == tokenAddress {
		return g.token(body)
	}
	if request.URL.Scheme != "https" || request.URL.Host != "bigquery.googleapis.com" && (request.URL.Host != "www.googleapis.com" || request.URL.Path != uploadPath) {
		g.t.Errorf("a request to %s", request.URL)
		return reply(http.StatusBadGateway, nil)
	}
	if request.Header.Get("Authorization") != "Bearer "+tokenOfFeed {
		return refusal(http.StatusUnauthorized, "authError", "Invalid Credentials")
	}
	path := request.URL.Path
	switch {
	case path == uploadPath:
		return g.upload(request, body)
	case path == jobsPath && request.Method == http.MethodPost:
		return g.insertJob(body)
	case strings.HasPrefix(path, jobsPath+"/"):
		return g.job(request.Context(), strings.TrimPrefix(path, jobsPath+"/"))
	case strings.HasPrefix(path, datasetsPath):
		dataset, rest, _ := strings.Cut(strings.TrimPrefix(path, datasetsPath), "/")
		return g.dataset(request, dataset, strings.TrimPrefix(strings.TrimPrefix(rest, "tables"), "/"), rest == "", body)
	}
	g.t.Errorf("no answer to %s %s", request.Method, path)
	return reply(http.StatusNotFound, nil)
}

func (g *google) token(body []byte) *http.Response {
	form, _ := url.ParseQuery(string(body))
	statement, err := jwt.Parse(form.Get("assertion"), func(statement *jwt.Token) (any, error) {
		if statement.Header["kid"] != keyIDOfFeed {
			return nil, fmt.Errorf("the key %v", statement.Header["kid"])
		}
		return &key().PublicKey, nil
	}, jwt.WithAudience(tokenAddress), jwt.WithIssuer(emailOfFeed), jwt.WithValidMethods([]string{"RS256"}), jwt.WithExpirationRequired())
	if err != nil || form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" ||
		statement.Claims.(jwt.MapClaims)["scope"] != "https://www.googleapis.com/auth/bigquery" {
		return reply(http.StatusBadRequest, object{"error": "invalid_grant"})
	}
	return reply(http.StatusOK, object{"access_token": tokenOfFeed, "expires_in": 3599, "token_type": "Bearer"})
}

func (g *google) may(permission string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.lacks[permission]
}

func accessDenied(permission string) *http.Response {
	return refusal(http.StatusForbidden, "accessDenied", "Access Denied: Permission "+permission+" denied (or it may not exist).")
}

func (g *google) dataset(request *http.Request, dataset, table string, itself bool, body []byte) *http.Response {
	if itself {
		if !g.may("bigquery.datasets.get") {
			return accessDenied("bigquery.datasets.get")
		}
		if dataset != g.name {
			return refusal(http.StatusNotFound, "notFound", "Not found: Dataset "+dataset)
		}
		described := object{"location": location}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.expires {
			described["defaultTableExpirationMs"], described["defaultPartitionExpirationMs"] = "3600000", "5184000000"
		}
		return reply(http.StatusOK, described)
	}
	table, tested := strings.CutSuffix(table, ":testIamPermissions")
	verb := map[string]string{http.MethodGet: "get", http.MethodPost: "create", http.MethodPatch: "update", http.MethodDelete: "delete"}[request.Method]
	if table == "" && verb == "get" {
		verb = "list"
	}
	switch {
	case tested:
		var asked struct{ Permissions []string }
		_ = json.Unmarshal(body, &asked)
		return reply(http.StatusOK, object{"permissions": slices.DeleteFunc(asked.Permissions, func(name string) bool { return !g.may(name) })})
	case !g.may("bigquery.tables." + verb):
		return accessDenied("bigquery.tables." + verb)
	case dataset != g.name:
		return refusal(http.StatusNotFound, "notFound", "Not found: Dataset "+dataset)
	}
	return g.metadata(verb, table, request.Header.Get("If-Match"), body)
}

// metadata answers for the tables of the dataset.
func (g *google) metadata(verb, table, etag string, body []byte) *http.Response {
	switch verb {
	case "list":
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(g.tables) == 0 {
			return reply(http.StatusOK, object{"kind": "bigquery#tableList", "totalItems": 0})
		}
		var list []object
		for _, resource := range g.tables {
			list = append(list, object{"tableReference": resource["tableReference"], "type": resource["type"]})
		}
		return reply(http.StatusOK, object{"kind": "bigquery#tableList", "tables": list})
	case "create":
		var wanted object
		_ = json.Unmarshal(body, &wanted)
		return g.create(wanted)
	}
	present := g.resource(table)
	if present == nil {
		return refusal(http.StatusNotFound, "notFound", "Not found: Table "+table)
	}
	switch verb {
	case "delete":
		g.remove(table)
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}
	case "update":
		if etag != present["etag"] {
			return refusal(http.StatusPreconditionFailed, "conditionNotMet", "Precondition Failed")
		}
		var changes object
		_ = json.Unmarshal(body, &changes)
		maps.Copy(present, changes)
		if changes["view"] != nil {
			g.remove(table)
			if refused := g.put(present); refused != nil {
				return refused
			}
		} else {
			g.with(func() { g.tables[table] = without(present, "etag") })
		}
		return reply(http.StatusOK, g.resource(table))
	}
	return reply(http.StatusOK, present)
}

// put makes a table or a view.
func (g *google) put(resource object) *http.Response {
	resource = without(resource, "etag")
	resource["location"] = location
	name := resource["tableReference"].(object)["tableId"].(string)
	resource["type"] = "TABLE"
	if described, ok := resource["view"].(object); ok {
		resource["type"] = "VIEW"
		answer, err := g.query("SELECT * FROM (" + described["query"].(string) + ") LIMIT 0")
		if err != nil {
			return refusal(http.StatusBadRequest, "invalidQuery", err.Error())
		}
		resource["schema"] = answer["schema"]
	} else {
		rows, err := g.emulator.take(fieldsOf(resource))
		if err != nil {
			return refusal(http.StatusBadRequest, "invalid", err.Error())
		}
		g.with(func() { g.rows[name] = rows })
	}
	g.with(func() { g.tables[name] = resource })
	return nil
}

func (g *google) remove(table string) {
	fields := fieldsOf(g.resource(table))
	g.mu.Lock()
	rows, stored := g.rows[table]
	delete(g.rows, table)
	delete(g.tables, table)
	g.mu.Unlock()
	if stored {
		if err := g.emulator.giveBack(rows, fields); err != nil {
			g.t.Error(err)
		}
	}
}

// clear gives all rows back.
func (g *google) clear() {
	for name := range maps.Clone(g.rows) {
		g.remove(name)
	}
}

var (
	named    = regexp.MustCompile("`" + project + "\\.(\\w+)\\.(\\w+)`")
	longList = regexp.MustCompile("(`\\w+`) IN \\((\\d+(?:, \\d+){99,})\\)")
	longPath = regexp.MustCompile(`JSON_QUERY\(e\.properties, '\$\.(\w+(?:\.\w+)+)'\)`)
)

// query runs statements over the rows that the emulator has. A view is its query, and a path of it that leads through
// another value is changed: in the emulator it fails where that is a text, while BigQuery gives NULL. So is a list of
// more items than a function of the emulator takes.
func (g *google) query(statements string) (object, error) {
	short := func(path string) string {
		value := "e.properties"
		for i, step := range strings.Split(longPath.FindStringSubmatch(path)[1], ".") {
			if i != 0 {
				value = "IF(STARTS_WITH(TO_JSON_STRING(" + value + "), '{'), " + value + ", JSON '{}')"
			}
			value = "JSON_QUERY(" + value + ", '$." + step + "')"
		}
		return value
	}
	var unknown error
	var resolve func(string) string
	resolve = func(query string) string {
		return named.ReplaceAllStringFunc(query, func(name string) string {
			parts := named.FindStringSubmatch(name)
			g.mu.Lock()
			rows, table := g.rows[parts[2]]
			described, view := g.tables[parts[2]]["view"].(object)
			g.mu.Unlock()
			switch {
			case parts[1] != g.name:
				return name
			case table:
				return g.emulator.quoted(rows)
			case view:
				return "(" + resolve(described["query"].(string)) + ")"
			}
			unknown = errors.New("Not found: Table " + name)
			return name
		})
	}
	statements = longPath.ReplaceAllStringFunc(resolve(statements), short)
	statements = longList.ReplaceAllString(statements, "$1 IN (SELECT CAST(item AS INT64) FROM UNNEST(SPLIT('$2', ', ')) AS item)")
	if unknown != nil {
		return nil, unknown
	}
	return g.emulator.query(statements)
}

func without(resource object, names ...string) object {
	resource = maps.Clone(resource)
	for _, name := range names {
		delete(resource, name)
	}
	return resource
}

// resource is a table with its etag, nil when there is none.
func (g *google) resource(table string) object {
	g.mu.Lock()
	defer g.mu.Unlock()
	found := g.tables[table]
	if found == nil {
		return nil
	}
	encoded, _ := json.Marshal(found)
	sum := sha256.Sum256(encoded)
	found = maps.Clone(found)
	found["etag"] = `"` + hex.EncodeToString(sum[:8]) + `"`
	return found
}

func (g *google) create(wanted object) *http.Response {
	name := wanted["tableReference"].(object)["tableId"].(string)
	if g.resource(name) != nil {
		return refusal(http.StatusConflict, "duplicate", "Already Exists: Table "+name)
	}
	g.mu.Lock()
	if g.expires {
		parts, partitioned := wanted["timePartitioning"].(object)
		if partitioned && parts["expirationMs"] == nil {
			parts["expirationMs"] = "5184000000"
		}
		if wanted["expirationTime"] == nil && !partitioned {
			wanted["expirationTime"] = strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
		}
	}
	g.mu.Unlock()
	if refused := g.put(wanted); refused != nil {
		return refused
	}
	return reply(http.StatusOK, g.resource(name))
}

// widen makes a table again with more columns, which the emulator would not add to the table itself.
func (g *google) widen(name string, fields []object) error {
	resource := g.resource(name)
	var names []string
	for _, field := range fieldsOf(resource) {
		names = append(names, "`"+field["name"].(string)+"`")
	}
	columns := strings.Join(names, ", ")
	g.mu.Lock()
	before := g.rows[name]
	g.mu.Unlock()
	narrow := fieldsOf(resource)
	resource["schema"] = object{"fields": fields}
	g.put(resource)
	if _, err := g.query("INSERT INTO `" + project + "." + g.name + "." + name + "` (" + columns + ") SELECT " + columns + " FROM " + g.emulator.quoted(before)); err != nil {
		return err
	}
	return g.emulator.giveBack(before, narrow)
}

func fieldsOf(resource object) []object {
	described, _ := resource["schema"].(object)
	if fields, ok := described["fields"].([]object); ok {
		return fields
	}
	list, _ := described["fields"].([]any)
	fields := make([]object, len(list))
	for i, field := range list {
		fields[i] = field.(object)
	}
	return fields
}

func (g *google) insertJob(body []byte) *http.Response {
	if !g.may("bigquery.jobs.create") {
		return accessDenied("bigquery.jobs.create")
	}
	var wanted struct {
		JobReference  struct{ JobID, Location string }
		Configuration struct {
			JobTimeoutMs string
			Query        struct {
				Query        string
				UseLegacySQL *bool
			}
		}
	}
	if err := json.Unmarshal(body, &wanted); err != nil {
		return refusal(http.StatusBadRequest, "invalid", err.Error())
	}
	if wanted.JobReference.Location != location || wanted.Configuration.JobTimeoutMs == "" || wanted.Configuration.Query.UseLegacySQL == nil {
		g.t.Errorf("a job as %s", body)
	}
	query := wanted.Configuration.Query.Query
	g.with(func() { g.queries = append(g.queries, query) })
	return g.start(wanted.JobReference.JobID, func(job *fakeJob) object { return g.execute(job, query) })
}

// start runs a job that goes on without its caller, as those of BigQuery do.
func (g *google) start(id string, work func(*fakeJob) object) *http.Response {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.jobs[id] != nil {
		return refusal(http.StatusConflict, "duplicate", "Already Exists: Job "+id)
	}
	job := &fakeJob{done: make(chan struct{}), cancelled: make(chan struct{})}
	g.jobs[id] = job
	g.late.Go(func() {
		defer close(job.done)
		job.failed = work(job)
	})
	return reply(http.StatusOK, object{"status": object{"state": "RUNNING"}})
}

func (g *google) job(ctx context.Context, path string) *http.Response {
	id, action, _ := strings.Cut(path, "/")
	g.mu.Lock()
	job := g.jobs[id]
	g.mu.Unlock()
	if job == nil {
		return refusal(http.StatusNotFound, "notFound", "Not found: Job "+id)
	}
	if action == "cancel" {
		return reply(http.StatusOK, object{"kind": "bigquery#jobCancelResponse"})
	}
	select {
	case <-job.done:
	case <-ctx.Done():
	case <-time.After(time.Second):
		return reply(http.StatusOK, object{"status": object{"state": "RUNNING"}})
	}
	if ctx.Err() != nil {
		return refusal(http.StatusServiceUnavailable, "backendError", "")
	}
	state := object{"state": "DONE"}
	if job.failed != nil {
		state["errorResult"] = job.failed
	}
	return reply(http.StatusOK, object{"status": state, "statistics": object{"rowLevelSecurityStatistics": object{"rowLevelSecurityApplied": job.rowSecurity}}})
}

var (
	changed  = regexp.MustCompile("(?:DELETE FROM|INSERT INTO|TRUNCATE TABLE|ALTER TABLE|ALTER VIEW) `([^`]+)`")
	limited  = regexp.MustCompile(`SELECT IF\(CURRENT_TIMESTAMP\(\) < TIMESTAMP '([^']+)', 0, ERROR\('([^']+)'\)\)`)
	copied   = regexp.MustCompile("CREATE TABLE `([^`]+)` COPY `([^`]+)` OPTIONS \\(description = '([^']+)'(?:, expiration_timestamp = TIMESTAMP '([^']+)', partition_expiration_days = (\\d+))?\\)")
	addition = regexp.MustCompile("ADD COLUMN IF NOT EXISTS `([^`]+)` ([A-Z0-9<>]+)")
)

// execute does what the emulator leaves out, and has it do the rest.
func (g *google) execute(job *fakeJob, query string) object {
	tables := map[string]bool{}
	for _, found := range changed.FindAllStringSubmatch(query, -1) {
		tables[found[1]] = true
	}
	for name := range tables {
		short := name[strings.LastIndex(name, ".")+1:]
		g.mu.Lock()
		held, policed, whole := g.held[short], false, false
		whole, policed = g.policed[short]
		busy := g.busy > 0 && strings.HasPrefix(query, "BEGIN")
		if busy {
			g.busy--
		}
		g.mu.Unlock()
		if held != nil {
			<-held
		}
		if policed && !whole {
			return object{"reason": "accessDenied", "message": "Access Denied: a row access policy"}
		}
		if busy {
			return object{"reason": "invalidQuery", "message": "Transaction is aborted due to concurrent update against table " + name}
		}
		if !g.may("bigquery.tables.updateData") {
			return object{"reason": "accessDenied", "message": "Access Denied: Table " + name}
		}
	}
	g.mu.Lock()
	sandbox := g.sandbox
	g.mu.Unlock()
	if sandbox && len(tables) != 0 {
		return object{"reason": "billingNotEnabled", "message": "Billing has not been enabled for this project. DML queries are not allowed in the free tier."}
	}
	for _, found := range limited.FindAllStringSubmatch(query, -1) {
		end, err := time.Parse("2006-01-02 15:04:05.000000-07", found[1])
		if err != nil {
			return object{"reason": "invalidQuery", "message": err.Error()}
		}
		if !time.Now().Before(end) {
			return object{"reason": "invalidQuery", "message": found[2]}
		}
	}
	g.mu.Lock()
	for _, found := range named.FindAllStringSubmatch(query, -1) {
		_, policed := g.policed[found[2]]
		job.rowSecurity = job.rowSecurity || policed
	}
	g.mu.Unlock()
	if parts := copied.FindStringSubmatch(query); parts != nil {
		return g.copy(parts)
	}
	if strings.HasPrefix(query, "ALTER") {
		return g.alter(query)
	}
	if _, err := g.query(query); err != nil {
		reason := "invalidQuery"
		if strings.HasPrefix(err.Error(), "Not found") {
			reason = "notFound"
		}
		g.t.Logf("a query failed: %v", err)
		return object{"reason": reason, "message": err.Error()}
	}
	return nil
}

func (g *google) alter(query string) object {
	name := changed.FindStringSubmatch(query)[1]
	name = name[strings.LastIndex(name, ".")+1:]
	resource := g.resource(name)
	if resource == nil {
		return object{"reason": "notFound", "message": "Not found: Table " + name}
	}
	fields := fieldsOf(resource)
	before := len(fields)
	for _, found := range addition.FindAllStringSubmatch(query, -1) {
		if slices.ContainsFunc(fields, func(field object) bool { return field["name"] == found[1] }) {
			continue
		}
		kind, mode := found[2], "NULLABLE"
		if item, ok := strings.CutPrefix(kind, "ARRAY<"); ok {
			kind, mode = strings.TrimSuffix(item, ">"), "REPEATED"
		}
		fields = append(fields, object{"name": found[1], "type": cmp.Or(map[string]string{"INT64": "INTEGER", "BOOL": "BOOLEAN"}[kind], kind), "mode": mode})
	}
	if len(fields) != before {
		if err := g.widen(name, fields); err != nil {
			return object{"reason": "invalidQuery", "message": err.Error()}
		}
	}
	return nil
}

// copy makes a table with the columns, the rows and the options of another one.
func (g *google) copy(parts []string) object {
	short := func(name string) string { return name[strings.LastIndex(name, ".")+1:] }
	source := g.resource(short(parts[2]))
	if source == nil {
		return object{"reason": "notFound", "message": "Not found: Table " + parts[2]}
	}
	wanted := without(source, "etag", "expirationTime")
	wanted["tableReference"] = object{"projectId": project, "datasetId": g.name, "tableId": short(parts[1])}
	wanted["description"] = parts[3]
	if parts[4] != "" {
		until, err := time.Parse("2006-01-02 15:04:05.000000-07", parts[4])
		if err != nil {
			return object{"reason": "invalidQuery", "message": err.Error()}
		}
		wanted["expirationTime"] = strconv.FormatInt(until.UnixMilli(), 10)
	}
	if response := g.create(wanted); response.StatusCode != http.StatusOK {
		return object{"reason": "duplicate", "message": "Already Exists: Table"}
	}
	if _, err := g.query("INSERT INTO `" + parts[1] + "` SELECT * FROM `" + parts[2] + "`"); err != nil {
		return object{"reason": "invalidQuery", "message": err.Error()}
	}
	return nil
}

var (
	part = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\*|\d+)$`)
	wide = regexp.MustCompile(`"row__\w+":\[?(?:-?\d+,)*-?\d{16,}[,}\]]`)
)

func (g *google) upload(request *http.Request, body []byte) *http.Response {
	if request.Method == http.MethodPost {
		if !g.may("bigquery.jobs.create") {
			return accessDenied("bigquery.jobs.create")
		}
		begun := &upload{}
		_ = json.Unmarshal(body, &begun.job)
		id := rand.Text()
		g.with(func() { g.uploads[id] = begun })
		response := reply(http.StatusOK, nil)
		g.with(func() {
			response.Header.Set("Location", "https://"+g.uploadHost+uploadPath+"?uploadType=resumable&upload_id="+id)
		})
		return response
	}
	g.mu.Lock()
	begun := g.uploads[request.URL.Query().Get("upload_id")]
	g.mu.Unlock()
	span := part.FindStringSubmatch(request.Header.Get("Content-Range"))
	if begun == nil || span == nil || span[1] != strconv.Itoa(begun.bytes.Len()) || span[2] != strconv.Itoa(begun.bytes.Len()+len(body)-1) {
		g.t.Errorf("a part of an upload with %q of %d bytes", request.Header.Get("Content-Range"), len(body))
		return refusal(http.StatusBadRequest, "invalid", "a wrong part")
	}
	begun.bytes.Write(body)
	if span[3] == "*" {
		if len(body)%(256<<10) != 0 {
			g.t.Errorf("a part of %d bytes", len(body))
		}
		response := reply(http.StatusPermanentRedirect, nil)
		response.Header.Set("Range", "bytes=0-"+span[2])
		return response
	}
	return g.start(begun.job["jobReference"].(object)["jobId"].(string), func(*fakeJob) object { return g.load(begun) })
}

func (g *google) load(begun *upload) object {
	into := begun.job["configuration"].(object)["load"].(object)["destinationTable"].(object)
	resource := g.resource(into["tableId"].(string))
	if resource == nil {
		return object{"reason": "notFound", "message": "Not found: Table"}
	}
	if wide.Match(begun.bytes.Bytes()) {
		g.t.Error("a whole number that JSON does not hold exactly")
	}
	g.mu.Lock()
	rows := g.rows[into["tableId"].(string)]
	g.mu.Unlock()
	if err := g.emulator.load(rows, fieldsOf(resource), begun.bytes.Bytes()); err != nil {
		return object{"reason": "invalid", "message": err.Error()}
	}
	return nil
}

// switchboard is a client for the stand-in of the check that runs.
type switchboard struct {
	mu  sync.Mutex
	now *google
}

func (s *switchboard) client() *http.Client { return &http.Client{Transport: s} }

func (s *switchboard) to(g *google) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = g
}

func (s *switchboard) RoundTrip(request *http.Request) (*http.Response, error) {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	return now.RoundTrip(request)
}
