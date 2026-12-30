package bigquery_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
)

// emulator is the one of BIGQUERY_TEST_URL. It holds the rows of the tests' tables and runs the queries over them.
//
// It has a catalog of its own that grows by all its tables with each one that is dropped, and breaks after some
// hundred. So no table is dropped: one that is not needed any more is emptied and used again.
type emulator struct {
	server  *url.URL
	dataset string

	mu   sync.Mutex
	free map[string][]string
}

var theEmulator = sync.OnceValues(func() (*emulator, error) {
	server, err := url.Parse(os.Getenv("BIGQUERY_TEST_URL"))
	if err != nil {
		return nil, err
	}
	e := &emulator{server: server, dataset: "tests_" + strings.ToLower(rand.Text()), free: map[string][]string{}}
	_, err = e.ask(http.MethodPost, "datasets", object{"datasetReference": object{"projectId": project, "datasetId": e.dataset}})
	return e, err
})

// newEmulator skips the test without an emulator. CI always has one.
func newEmulator(t testing.TB) *emulator {
	t.Helper()
	if os.Getenv("BIGQUERY_TEST_URL") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("BIGQUERY_TEST_URL is not set")
		}
		t.Skip("BIGQUERY_TEST_URL is not set")
	}
	e, err := theEmulator()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *emulator) ask(method, path string, body any) (object, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return e.send(method, "bigquery/v2/projects/"+project+"/"+path, "application/json", encoded)
}

func (e *emulator) send(method, path, kind string, body []byte) (object, error) {
	request, err := http.NewRequestWithContext(context.Background(), method, strings.TrimSuffix(e.server.String(), "/")+"/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", kind)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	var answer object
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	_ = decoder.Decode(&answer)
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the emulator answers %s %d %v", path, response.StatusCode, answer)
	}
	return answer, nil
}

// take gives an empty table with these fields.
func (e *emulator) take(fields []object) (string, error) {
	kind, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if free := e.free[string(kind)]; len(free) != 0 {
		e.free[string(kind)] = free[1:]
		return free[0], nil
	}
	name := "t_" + strings.ToLower(rand.Text())
	_, err = e.ask(http.MethodPost, "datasets/"+e.dataset+"/tables", object{
		"tableReference": object{"projectId": project, "datasetId": e.dataset, "tableId": name}, "schema": object{"fields": fields},
	})
	return name, err
}

func (e *emulator) giveBack(name string, fields []object) error {
	if _, err := e.query("TRUNCATE TABLE " + e.quoted(name)); err != nil {
		return err
	}
	kind, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.free[string(kind)] = append(e.free[string(kind)], name)
	return nil
}

func (e *emulator) quoted(name string) string {
	return "`" + project + "." + e.dataset + "." + name + "`"
}

// query runs statements. The job is deleted, as the emulator reads all it has had at each request.
func (e *emulator) query(statements string) (object, error) {
	answer, err := e.ask(http.MethodPost, "queries", object{"query": statements, "useLegacySql": false})
	if err != nil {
		return nil, err
	}
	return answer, e.forget(answer["jobReference"].(object)["jobId"].(string))
}

func (e *emulator) forget(job string) error {
	_, err := e.ask(http.MethodDelete, "jobs/"+job+"/delete", nil)
	return err
}

// load runs a load job with the lines of an upload.
func (e *emulator) load(into string, fields []object, lines []byte) error {
	id := rand.Text()
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	described, _ := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
	_ = json.NewEncoder(described).Encode(object{
		"jobReference": object{"projectId": project, "jobId": id},
		"configuration": object{"load": object{
			"destinationTable": object{"projectId": project, "datasetId": e.dataset, "tableId": into},
			"sourceFormat":     "NEWLINE_DELIMITED_JSON", "createDisposition": "CREATE_NEVER", "schema": object{"fields": fields},
		}},
	})
	content, _ := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	_, _ = content.Write(lines)
	_ = writer.Close()
	_, err := e.send(http.MethodPost, "upload/bigquery/v2/projects/"+project+"/jobs?uploadType=multipart", "multipart/related; boundary="+writer.Boundary(), form.Bytes())
	if err != nil {
		return err
	}
	return e.forget(id)
}
