package getcourse_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/getcourse"
)

var (
	//go:embed testdata/users.json
	sampleUsers string
)

const (
	started = `{"success":true,"info":{"export_id":77},"error":false}`
	busy    = `{"success":false,"error":true,"error_code":905,"error_message":"busy"}`
	waiting = `{"success":false,"error":true,"error_code":909,"error_message":"Файл еще не создан"}`
	limited = `{"success":false,"error":true,"error_code":903,"error_message":"Слишком много запросов"}`
	nothing = `{"success":false,"error":true,"error_message":"Файл не создан, попробуйте другой фильтр"}`
	denied  = `{"success":false,"error":"Неавторизованное API-обращение"}`
)

var credentials = map[string]string{"account": "example-school", "apiKey": "example-key"}

type reply struct {
	status  int
	body    string
	failure error
	// stall keeps the answer until the request is given up.
	stall bool
}

// api answers each path below the account's API and keeps what it was asked.
type api struct {
	replies map[string]reply
	calls   []string
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	query := req.URL.Query()
	if req.Method == http.MethodPost {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		query = req.PostForm
	}
	if req.URL.Scheme != "https" || req.URL.Host != "example-school.getcourse.ru" || query.Get("key") != "example-key" {
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	path := strings.TrimPrefix(req.URL.Path, "/pl/api/account/")
	query.Del("key")
	s.calls = append(s.calls, path+"?"+query.Encode())
	r, ok := s.replies[path]
	if !ok {
		r = reply{status: http.StatusNotFound}
	}
	if r.stall {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	if r.failure != nil {
		return nil, r.failure
	}
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return &http.Response{
		StatusCode: r.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(r.body)), Request: req,
	}, nil
}

func each(t *testing.T, replies map[string]reply, run func(t *testing.T, executor integrations.Executor, service *api)) {
	t.Helper()
	eachSet(t, replies, nil, run)
}

func eachSet(t *testing.T, replies map[string]reply, settings []getcourse.Setting, run func(t *testing.T, executor integrations.Executor, service *api)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			service := &api{replies: replies}
			registry := executor.NewRegistry()
			if err := registry.Register(getcourse.NewWith(&http.Client{Transport: service}, settings...)); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if remote {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, service)
		})
	}
}

func request(stream string, checkpoint []byte) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: getcourse.ID, SettingsVersion: getcourse.SettingsVersion, Id: "example-school", Access: integrations.ByCredentials(credentials)},
		StreamId: stream, SyncMode: "manual", Window: &v1.ImportReadWindow{}, Checkpoint: checkpoint,
	}
}

func page(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	reply, err := executor.ReadImportPage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// aged makes the export of a checkpoint as old as said.
func aged(t *testing.T, checkpoint []byte, age time.Duration) []byte {
	t.Helper()
	var position map[string]any
	if err := json.Unmarshal(checkpoint, &position); err != nil {
		t.Fatal(err)
	}
	position["s"] = time.Now().Add(-age).Unix()
	out, err := json.Marshal(position)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// exported is the checkpoint of a year's export asked for a minute ago.
func exported(t *testing.T) []byte {
	t.Helper()
	return aged(t, []byte(`{"w":[["2024-01-01","2024-12-31"]],"e":77}`), time.Minute)
}

func TestUsersAreExportedAndRead(t *testing.T) {
	replies := map[string]reply{"users": {body: started}, "exports/77": {body: sampleUsers}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		first := page(t, executor, request("users", nil))
		if first.GetComplete() || len(first.GetOperations()) != 0 || len(first.GetCheckpoint()) == 0 {
			t.Fatalf("start = %v", first)
		}
		if len(service.calls) != 1 || !strings.Contains(service.calls[0], "created_at%5Bfrom%5D=2010-01-01") {
			t.Fatalf("calls = %v", service.calls)
		}
		// An export just asked for is not checked, which would spend a request.
		soon := page(t, executor, request("users", first.GetCheckpoint()))
		if soon.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || len(service.calls) != 1 {
			t.Fatalf("soon = %v, calls = %v", soon, service.calls)
		}
		rows := page(t, executor, request("users", aged(t, first.GetCheckpoint(), time.Minute)))
		if !rows.GetComplete() || len(rows.GetCheckpoint()) != 0 || len(rows.GetOperations()) != 3 {
			t.Fatalf("rows = %v", rows)
		}
		laura := rows.GetOperations()[0].GetCustomer()
		if laura.GetExternalId() != "101" || laura.GetEmail() != "laura@example.com" || laura.GetFirstName() != "Laura" ||
			laura.GetLastName() != "Palmer" || laura.GetPhone() != "+16505550123" || laura.GetEmailSubscription() != nil {
			t.Errorf("customer = %v", laura)
		}
		if rows.GetOperations()[1].GetSkipped().GetExternalId() != "102" || rows.GetOperations()[2].GetCustomer().GetExternalId() != "103" {
			t.Errorf("rows = %v", rows)
		}
		if phone := rows.GetOperations()[2].GetCustomer().GetPhone(); phone != "+79000000000" {
			t.Errorf("phone typed without its plus = %q", phone)
		}
	})
}

func users(count int) string {
	rows := make([]string, count)
	for i := range rows {
		rows[i] = fmt.Sprintf(`["%d","p%d@example.com"]`, i+1, i)
	}
	return `{"success":true,"info":{"fields":["id","Email"],"items":[` + strings.Join(rows, ",") + `]}}`
}

func TestAnExportIsPagedToItsEnd(t *testing.T) {
	each(t, map[string]reply{"exports/77": {body: users(1201)}}, func(t *testing.T, executor integrations.Executor, _ *api) {
		checkpoint, sizes := exported(t), []int{}
		for range 5 {
			reply := page(t, executor, request("users", checkpoint))
			sizes, checkpoint = append(sizes, len(reply.GetOperations())), reply.GetCheckpoint()
			if reply.GetComplete() {
				break
			}
		}
		if fmt.Sprint(sizes) != "[500 500 201]" {
			t.Fatalf("pages = %v", sizes)
		}
	})
}

func TestALargeExportIsAskedForInHalves(t *testing.T) {
	replies := map[string]reply{"exports/77": {body: users(5001)}, "users": {body: started}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		split := page(t, executor, request("users", exported(t)))
		if len(split.GetOperations()) != 0 || split.GetComplete() {
			t.Fatalf("split = %v", split)
		}
		page(t, executor, request("users", split.GetCheckpoint()))
		want := "users?created_at%5Bfrom%5D=2024-01-01&created_at%5Bto%5D=2024-07-01"
		if service.calls[len(service.calls)-1] != want {
			t.Fatalf("calls = %v", service.calls)
		}
	})
}

func TestAnEmptyPeriodIsPassed(t *testing.T) {
	each(t, map[string]reply{"users": {body: nothing}, "exports/77": {body: nothing}}, func(t *testing.T, executor integrations.Executor, _ *api) {
		for _, checkpoint := range [][]byte{nil, exported(t)} {
			if reply := page(t, executor, request("users", checkpoint)); !reply.GetComplete() || reply.GetIssue().GetKind() != 0 {
				t.Fatalf("reply = %v", reply)
			}
		}
	})
}

func TestRefusalsOfAnExport(t *testing.T) {
	for name, tc := range map[string]struct {
		reply reply
		issue v1.IssueKind
	}{
		"not ready":   {reply{body: waiting}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"busy":        {reply{body: busy}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"the limit":   {reply{body: limited}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"no network":  {reply{failure: errors.New("down")}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"the key":     {reply{body: denied}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"code 901":    {reply{body: `{"success":false,"error":true,"error_code":901}`}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"a redirect":  {reply{status: http.StatusFound}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a page":      {reply{body: "<html>"}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"another one": {reply{body: `{"success":false}`}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"exports/77": tc.reply}, func(t *testing.T, executor integrations.Executor, _ *api) {
				reply := page(t, executor, request("users", exported(t)))
				if reply.GetIssue().GetKind() != tc.issue || len(reply.GetCheckpoint()) != 0 || len(reply.GetOperations()) != 0 ||
					strings.Contains(reply.String(), "example-key") {
					t.Fatalf("reply = %v", reply)
				}
			})
		})
	}
}

// A period of two dates cannot be halved.
const narrow = `{"w":[["2024-01-01","2024-01-02"]],"e":77,"s":1}`

func halved(t *testing.T, reply *v1.ReadImportPageResponse) {
	t.Helper()
	checkpoint := string(reply.GetCheckpoint())
	if reply.GetIssue().GetKind() != 0 || reply.GetComplete() ||
		checkpoint != `{"w":[["2024-07-01","2024-12-31"],["2024-01-01","2024-07-01"]]}` {
		t.Fatalf("reply = %v", reply)
	}
}

func TestAnExportUnreadyForLongIsAskedForInHalves(t *testing.T) {
	always := []getcourse.Setting{getcourse.Look(func() bool { return true })}
	eachSet(t, map[string]reply{"exports/77": {body: waiting}}, always, func(t *testing.T, executor integrations.Executor, _ *api) {
		halved(t, page(t, executor, request("users", aged(t, exported(t), 3*time.Hour))))
		reply := page(t, executor, request("users", []byte(narrow)))
		if reply.GetIssue().GetKind() != 0 || string(reply.GetCheckpoint()) != `{"w":[["2024-01-01","2024-01-02"]]}` {
			t.Fatalf("a period that cannot be halved = %v", reply)
		}
	})
}

func TestAnExportGoneForLongIsAskedForAgain(t *testing.T) {
	eachSet(t, nil, []getcourse.Setting{getcourse.Look(func() bool { return true })},
		func(t *testing.T, executor integrations.Executor, _ *api) {
			reply := page(t, executor, request("users", []byte(narrow)))
			if reply.GetIssue().GetKind() != 0 || string(reply.GetCheckpoint()) != `{"w":[["2024-01-01","2024-01-02"]]}` {
				t.Fatalf("reply = %v", reply)
			}
		})
}

func TestASlowExportIsAskedAfterLessOften(t *testing.T) {
	never := []getcourse.Setting{getcourse.Look(func() bool { return false })}
	eachSet(t, map[string]reply{"exports/77": {body: waiting}}, never, func(t *testing.T, executor integrations.Executor, service *api) {
		young := page(t, executor, request("users", exported(t)))
		old := page(t, executor, request("users", aged(t, exported(t), 10*time.Minute)))
		if young.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || old.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED ||
			len(service.calls) != 1 {
			t.Fatalf("young = %v, old = %v, calls = %v", young, old, service.calls)
		}
	})
}

func TestADownloadThatTakesTooLongIsAskedForInHalves(t *testing.T) {
	short := []getcourse.Setting{getcourse.DownloadTime(20 * time.Millisecond)}
	eachSet(t, map[string]reply{"exports/77": {stall: true}}, short, func(t *testing.T, executor integrations.Executor, _ *api) {
		halved(t, page(t, executor, request("users", exported(t))))
		refused := page(t, executor, request("users", aged(t, []byte(narrow), time.Minute)))
		if refused.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || len(refused.GetCheckpoint()) != 0 {
			t.Fatalf("a period that cannot be halved = %v", refused)
		}
	})
}

func TestAnExportTooLargeForOnePeriodIsRefused(t *testing.T) {
	large := strings.Repeat(" ", 16<<20) + users(1)
	each(t, map[string]reply{"exports/77": {body: large}}, func(t *testing.T, executor integrations.Executor, _ *api) {
		halved(t, page(t, executor, request("users", exported(t))))
		refused := page(t, executor, request("users", aged(t, []byte(narrow), time.Minute)))
		if refused.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED || len(refused.GetCheckpoint()) != 0 {
			t.Fatalf("a period that cannot be halved = %v", refused)
		}
	})
}

func TestAnUnreadableExportIsAnErrorWithoutTheKey(t *testing.T) {
	for _, body := range []string{`{"success":true,"info":{}}`, `{"success":true,"info":{"fields":["x"],"items":[["1"]]}}`} {
		each(t, map[string]reply{"exports/77": {body: body}}, func(t *testing.T, executor integrations.Executor, _ *api) {
			_, err := executor.ReadImportPage(t.Context(), request("users", exported(t)))
			if err == nil || strings.Contains(err.Error(), "example-key") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestAPageIsRefusedBeforeAnyRequest(t *testing.T) {
	other, host, changes := request("users", nil), request("users", nil), request("users", nil)
	other.Account.Id = "another-school"
	host.Account.Access = integrations.ByCredentials(map[string]string{"account": "example.com/x", "apiKey": "example-key"})
	changes.Window = &v1.ImportReadWindow{UpdatedFrom: "2024-03-01T00:00:00Z"}
	for name, tc := range map[string]struct {
		request *v1.ReadImportPageRequest
		issue   v1.IssueKind
	}{
		"another account": {other, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a host":          {host, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"changes":         {changes, v1.IssueKind_ISSUE_KIND_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, service *api) {
				if reply := page(t, executor, tc.request); reply.GetIssue().GetKind() != tc.issue || len(service.calls) != 0 {
					t.Fatalf("reply = %v, calls = %v", reply, service.calls)
				}
			})
		})
	}
}

func TestTheConnectionIsChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		issue v1.IssueKind
	}{
		"right": {`{"success":true,"info":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"wrong": {denied, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"fields": {body: tc.body}}, func(t *testing.T, executor integrations.Executor, _ *api) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: getcourse.ID, SettingsVersion: getcourse.SettingsVersion, Access: integrations.ByCredentials(credentials)},
				})
				if err != nil || report.GetIssue().GetKind() != tc.issue || (tc.issue == 0) != (report.GetAccountId() == "example-school") {
					t.Fatalf("report = %v, %v", report, err)
				}
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	service := &api{replies: map[string]reply{"fields": {body: `{"success":true,"info":[]}`}}}
	if err := registry.Register(getcourse.New(&http.Client{Transport: service})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, getcourse.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: getcourse.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccountId() != "example-school" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAnExportWithoutItsRows(t *testing.T) {
	export := func(info string) map[string]reply {
		return map[string]reply{"users": {body: started}, "exports/77": {body: `{"success":true,"info":` + info + `}`}}
	}
	each(t, export(`{"fields":["id","Email"]}`), func(t *testing.T, executor integrations.Executor, _ *api) {
		reply, err := executor.ReadImportPage(t.Context(), request("users", exported(t)))
		if err == nil || reply.GetComplete() {
			t.Errorf("reply = %v, %v", reply, err)
		}
	})
	each(t, export(`{"fields":["id","Email"],"items":[]}`), func(t *testing.T, executor integrations.Executor, _ *api) {
		if reply := page(t, executor, request("users", exported(t))); reply.GetIssue() != nil || !reply.GetComplete() {
			t.Errorf("an empty export: %v", reply)
		}
	})
}
