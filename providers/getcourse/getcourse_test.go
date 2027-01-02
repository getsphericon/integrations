package getcourse_test

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/getcourse"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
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

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status  int
	body    string
	failure error
	// stall keeps the answer until the request is given up.
	stall bool
}

// api answers each path below the account's API and keeps what it was asked, without the key.
type api struct {
	replies map[string]reply
	calls   []string
	queries []url.Values
}

func (s *api) RoundTrip(req *http.Request) (*http.Response, error) {
	query := req.URL.Query()
	if req.Method == http.MethodPost {
		// A form that cannot be read has no key, so it is refused below.
		_ = req.ParseForm()
		query = req.PostForm
	}
	if req.URL.Scheme != "https" || req.URL.Host != "example-school.getcourse.ru" || query.Get("key") != "example-key" {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	path := strings.TrimPrefix(req.URL.Path, "/pl/api/account/")
	query.Del("key")
	s.calls = append(s.calls, req.Method+" "+path)
	s.queries = append(s.queries, query)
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

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, replies map[string]reply, run func(t *testing.T, executor integrations.Executor, service *api)) {
	t.Helper()
	eachSet(t, replies, nil, run)
}

func eachSet(t *testing.T, replies map[string]reply, settings []getcourse.Setting, run func(t *testing.T, executor integrations.Executor, service *api)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			service := &api{replies: replies}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(getcourse.NewWith(&http.Client{Transport: service}, settings...)))
			var executor integrations.Executor = registry
			if mode == "grpc" {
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
	require.NoError(t, err)
	return reply
}

// aged makes the export of a checkpoint as old as said.
func aged(t *testing.T, checkpoint []byte, age time.Duration) []byte {
	t.Helper()
	// It is added, as a checkpoint written by hand may have no time.
	return []byte(jsontest.Edit(t, string(checkpoint), jsontest.Add("/s", time.Now().Add(-age).Unix())))
}

const (
	// year is the checkpoint of the export of a year, with no time it was asked for.
	year = `{"w":[["2024-01-01","2024-12-31"]],"e":77}`
	// narrow is that of two dates, a period that cannot be halved, asked for long ago.
	narrow = `{"w":[["2024-01-01","2024-01-02"]],"e":77,"s":1}`
)

// exported is the checkpoint of a year's export asked for a minute ago.
func exported(t *testing.T) []byte {
	t.Helper()
	return aged(t, []byte(year), time.Minute)
}

// period is the query of an export filtered by these dates.
func period(filter, from, to string) url.Values {
	return url.Values{filter + "[from]": {from}, filter + "[to]": {to}}
}

// leftOut is a record the import names but cannot return.
func leftOut(id string, reason v1.SkippedRecordReason) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: id, Reason: reason}}}
}

func TestUsersAreExportedAndRead(t *testing.T) {
	replies := map[string]reply{"users": {body: started}, "exports/77": {body: sampleUsers}}
	tomorrow := func() string { return time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly) }
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		// The day can change during the call.
		before := tomorrow()
		first := page(t, executor, request("users", nil))
		after := tomorrow()
		assert.Nil(t, first.GetIssue())
		assert.False(t, first.GetComplete())
		assert.Empty(t, first.GetOperations())
		require.NotEmpty(t, first.GetCheckpoint())
		require.Equal(t, []string{"GET users"}, service.calls)
		assert.Equal(t, "2010-01-01", service.queries[0].Get("created_at[from]"))
		assert.Contains(t, []string{before, after}, service.queries[0].Get("created_at[to]"))

		// An export just asked for is not checked, which would spend a request.
		soon := page(t, executor, request("users", first.GetCheckpoint()))
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, soon.GetIssue().GetKind())
		assert.Equal(t, []string{"GET users"}, service.calls)

		rows := page(t, executor, request("users", aged(t, first.GetCheckpoint(), time.Minute)))
		assert.True(t, rows.GetComplete())
		assert.Empty(t, rows.GetCheckpoint())
		customer := func(customer *v1.Customer) *v1.ImportOperation {
			return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
		}
		assert.Empty(t, cmp.Diff([]*v1.ImportOperation{
			customer(&v1.Customer{ExternalId: "101", Email: "laura@example.com", Phone: "+16505550123", FirstName: "Laura", LastName: "Palmer"}),
			leftOut("102", v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID),
			// Its phone is typed without the plus.
			customer(&v1.Customer{ExternalId: "103", Email: "dale@example.com", Phone: "+79000000000", FirstName: "Dale"}),
		}, rows.GetOperations(), protocmp.Transform()))
		assert.Equal(t, []string{"GET users", "GET exports/77"}, service.calls)
	})
}

// users is an export of users with the ids from 1 to count.
func users(count int) string {
	rows := lo.Times(count, func(i int) list {
		id := strconv.Itoa(i + 1)
		return list{id, "p" + id + "@example.com"}
	})
	return jsontest.Of(object{"success": true, "info": object{"fields": list{"id", "Email"}, "items": rows}})
}

func TestAnExportIsPagedToItsEnd(t *testing.T) {
	all := lo.Times(1201, func(i int) string { return strconv.Itoa(i + 1) })
	each(t, map[string]reply{"exports/77": {body: users(1201)}}, func(t *testing.T, executor integrations.Executor, _ *api) {
		checkpoint, complete := exported(t), false
		var sizes []int
		var ids []string
		for range 5 {
			reply := page(t, executor, request("users", checkpoint))
			sizes, checkpoint = append(sizes, len(reply.GetOperations())), reply.GetCheckpoint()
			for _, operation := range reply.GetOperations() {
				ids = append(ids, operation.GetCustomer().GetExternalId())
			}
			if complete = reply.GetComplete(); complete {
				break
			}
		}
		assert.True(t, complete)
		assert.Equal(t, []int{500, 500, 201}, sizes)
		assert.Equal(t, all, ids)
	})
}

// halved checks that the export of the year is to be asked for again in halves, the earlier one first.
func halved(t *testing.T, reply *v1.ReadImportPageResponse) {
	t.Helper()
	goesOn(t, reply, `{"w":[["2024-07-01","2024-12-31"],["2024-01-01","2024-07-01"]]}`)
}

// again checks that the export of the two dates is to be asked for again.
func again(t *testing.T, reply *v1.ReadImportPageResponse) {
	t.Helper()
	goesOn(t, reply, `{"w":[["2024-01-01","2024-01-02"]]}`)
}

// goesOn checks that a page returned nothing but the checkpoint to go on from.
func goesOn(t *testing.T, reply *v1.ReadImportPageResponse, checkpoint string) {
	t.Helper()
	assert.Nil(t, reply.GetIssue())
	assert.False(t, reply.GetComplete())
	assert.Empty(t, reply.GetOperations())
	jsontest.Same(t, reply.GetCheckpoint(), checkpoint)
}

func TestALargeExportIsAskedForInHalves(t *testing.T) {
	replies := map[string]reply{"exports/77": {body: users(5001)}, "users": {body: started}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
		split := page(t, executor, request("users", exported(t)))
		halved(t, split)
		page(t, executor, request("users", split.GetCheckpoint()))
		require.Equal(t, []string{"GET exports/77", "GET users"}, service.calls)
		assert.Equal(t, period("created_at", "2024-01-01", "2024-07-01"), service.queries[1])
	})
}

func TestAnEmptyPeriodIsPassed(t *testing.T) {
	for name, test := range map[string]struct {
		checkpoint []byte
		calls      []string
	}{
		"when it is asked for": {nil, []string{"GET users"}},
		"when it is read":      {exported(t), []string{"GET exports/77"}},
	} {
		t.Run(name, func(t *testing.T) {
			replies := map[string]reply{"users": {body: nothing}, "exports/77": {body: nothing}}
			each(t, replies, func(t *testing.T, executor integrations.Executor, service *api) {
				reply := page(t, executor, request("users", test.checkpoint))
				assert.Nil(t, reply.GetIssue())
				assert.True(t, reply.GetComplete())
				assert.Empty(t, reply.GetOperations())
				assert.Equal(t, test.calls, service.calls)
			})
		})
	}
}

func TestRefusalsOfAnExport(t *testing.T) {
	for name, test := range map[string]struct {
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
			each(t, map[string]reply{"exports/77": test.reply}, func(t *testing.T, executor integrations.Executor, service *api) {
				reply := page(t, executor, request("users", exported(t)))
				assert.Equal(t, test.issue, reply.GetIssue().GetKind())
				assert.False(t, reply.GetComplete())
				assert.Empty(t, reply.GetCheckpoint())
				assert.Empty(t, reply.GetOperations())
				assert.NotContains(t, reply.String(), "example-key")
				// An export just asked for is refused as THROTTLED without a request.
				assert.Equal(t, []string{"GET exports/77"}, service.calls)
			})
		})
	}
}

func TestAnExportUnreadyForLongIsAskedForAgain(t *testing.T) {
	always := []getcourse.Setting{getcourse.Look(func() bool { return true })}
	for name, test := range map[string]struct {
		checkpoint []byte
		want       func(*testing.T, *v1.ReadImportPageResponse)
	}{
		"in halves":                     {aged(t, []byte(year), 3*time.Hour), halved},
		"whole when it cannot be split": {[]byte(narrow), again},
	} {
		t.Run(name, func(t *testing.T) {
			eachSet(t, map[string]reply{"exports/77": {body: waiting}}, always, func(t *testing.T, executor integrations.Executor, _ *api) {
				test.want(t, page(t, executor, request("users", test.checkpoint)))
			})
		})
	}
}

func TestAnExportGoneForLongIsAskedForAgain(t *testing.T) {
	always := []getcourse.Setting{getcourse.Look(func() bool { return true })}
	eachSet(t, nil, always, func(t *testing.T, executor integrations.Executor, service *api) {
		again(t, page(t, executor, request("users", []byte(narrow))))
		assert.Equal(t, []string{"GET exports/77"}, service.calls)
	})
}

func TestASlowExportIsAskedAfterLessOften(t *testing.T) {
	never := []getcourse.Setting{getcourse.Look(func() bool { return false })}
	for name, test := range map[string]struct {
		age   time.Duration
		calls []string
	}{
		"young": {time.Minute, []string{"GET exports/77"}},
		"old":   {10 * time.Minute, nil},
	} {
		t.Run(name, func(t *testing.T) {
			eachSet(t, map[string]reply{"exports/77": {body: waiting}}, never, func(t *testing.T, executor integrations.Executor, service *api) {
				reply := page(t, executor, request("users", aged(t, []byte(year), test.age)))
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_THROTTLED, reply.GetIssue().GetKind())
				assert.Equal(t, test.calls, service.calls)
			})
		})
	}
}

// refusedOrHalved reads an export that cannot be downloaded: that of a year, which is halved, and that of two dates,
// which is refused with the issue.
func refusedOrHalved(t *testing.T, answer reply, settings []getcourse.Setting, issue v1.IssueKind) {
	t.Helper()
	for name, test := range map[string]struct {
		checkpoint string
		want       func(*testing.T, *v1.ReadImportPageResponse)
	}{
		"a year": {year, halved},
		"two dates": {narrow, func(t *testing.T, reply *v1.ReadImportPageResponse) {
			t.Helper()
			assert.Equal(t, issue, reply.GetIssue().GetKind())
			assert.False(t, reply.GetComplete())
			assert.Empty(t, reply.GetCheckpoint())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			eachSet(t, map[string]reply{"exports/77": answer}, settings, func(t *testing.T, executor integrations.Executor, service *api) {
				test.want(t, page(t, executor, request("users", aged(t, []byte(test.checkpoint), time.Minute))))
				assert.Equal(t, []string{"GET exports/77"}, service.calls)
			})
		})
	}
}

func TestADownloadThatTakesTooLongIsAskedForInHalves(t *testing.T) {
	short := []getcourse.Setting{getcourse.DownloadTime(20 * time.Millisecond)}
	refusedOrHalved(t, reply{stall: true}, short, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
}

func TestAnExportTooLargeForOnePeriodIsRefused(t *testing.T) {
	large := strings.Repeat(" ", 16<<20) + users(1)
	refusedOrHalved(t, reply{body: large}, nil, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)
}

func TestAPageIsRefusedBeforeAnyRequest(t *testing.T) {
	other, host, changes := request("users", nil), request("users", nil), request("users", nil)
	other.Account.Id = "another-school"
	// The account's id is the same, so that only the name itself is refused.
	host.Account.Id = "example.com/x"
	host.Account.Access = integrations.ByCredentials(map[string]string{"account": "example.com/x", "apiKey": "example-key"})
	changes.Window = &v1.ImportReadWindow{UpdatedFrom: "2024-03-01T00:00:00Z"}
	for name, test := range map[string]struct {
		request *v1.ReadImportPageRequest
		issue   v1.IssueKind
	}{
		"another account": {other, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a host":          {host, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"changes":         {changes, v1.IssueKind_ISSUE_KIND_UNSUPPORTED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, service *api) {
				assert.Equal(t, test.issue, page(t, executor, test.request).GetIssue().GetKind())
				assert.Empty(t, service.calls)
			})
		})
	}
}

func check(t *testing.T, executor integrations.Executor, version uint32, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: getcourse.ID, SettingsVersion: version, Access: integrations.ByCredentials(account)},
	})
	require.NoError(t, err)
	return report
}

func TestTheConnectionIsChecked(t *testing.T) {
	for name, test := range map[string]struct {
		body   string
		access v1.CheckState
		issue  v1.IssueKind
		id     string
	}{
		"right": {body: `{"success":true,"info":[]}`, access: v1.CheckState_CHECK_STATE_AVAILABLE, id: "example-school"},
		"wrong": {body: denied, access: v1.CheckState_CHECK_STATE_UNAVAILABLE, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"fields": {body: test.body}}, func(t *testing.T, executor integrations.Executor, service *api) {
				report := check(t, executor, getcourse.SettingsVersion, credentials)
				assert.Equal(t, test.access, report.GetAccess())
				assert.Equal(t, test.issue, report.GetIssue().GetKind())
				assert.Equal(t, test.id, report.GetAccountId())
				require.Equal(t, []string{"POST fields"}, service.calls)
				assert.Equal(t, url.Values{"action": {"get"}}, service.queries[0])
			})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	service := &api{replies: map[string]reply{"fields": {body: `{"success":true,"info":[]}`}}}
	require.NoError(t, registry.Register(getcourse.New(&http.Client{Transport: service})))
	integrationstest.SettingsVersions(t, registry, getcourse.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			assert.Equal(t, "example-school", check(t, executor, version, example.Account).GetAccountId())
		})
}

func TestAnExportThatCannotBeReadIsNoEnd(t *testing.T) {
	for name, info := range map[string]string{
		"no fields and no rows": `{}`,
		"no rows":               `{"fields":["id","Email"]}`,
		"no known field":        `{"fields":["x"],"items":[["1"]]}`,
	} {
		t.Run(name, func(t *testing.T) {
			body := jsontest.Of(object{"success": true, "info": json.RawMessage(info)})
			each(t, map[string]reply{"exports/77": {body: body}}, func(t *testing.T, executor integrations.Executor, service *api) {
				reply, err := executor.ReadImportPage(t.Context(), request("users", exported(t)))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.NotContains(t, err.Error(), "example-key")
				assert.False(t, reply.GetComplete())
				assert.Equal(t, []string{"GET exports/77"}, service.calls)
			})
		})
	}
}

func TestAnExportWithoutRowsIsTheEnd(t *testing.T) {
	replies := map[string]reply{"exports/77": {body: `{"success":true,"info":{"fields":["id","Email"],"items":[]}}`}}
	each(t, replies, func(t *testing.T, executor integrations.Executor, _ *api) {
		reply := page(t, executor, request("users", exported(t)))
		assert.Nil(t, reply.GetIssue())
		assert.True(t, reply.GetComplete())
		assert.Empty(t, reply.GetOperations())
	})
}
