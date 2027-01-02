package metaads_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/metaads"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	unsupported = v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	invalid     = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup       = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
	down        = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	rejected    = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED

	ready      = v1.AdAudienceState_AD_AUDIENCE_STATE_READY
	processing = v1.AdAudienceState_AD_AUDIENCE_STATE_PROCESSING
	small      = v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	accountID    = "1000000000000001"
	token        = "example-token"
	audienceName = "Buyers fixture"

	checkCall   = "GET /act_N"
	listCall    = "GET /act_N/customaudiences"
	createCall  = "POST /act_N/customaudiences"
	uploadCall  = "POST /N/usersreplace"
	readCall    = "GET /N"
	deleteCall  = "DELETE /N"
	workingBody = `{"account_id":"1000000000000001","account_status":1,"tos_accepted":{"custom_audience_tos":1},"id":"act_1000000000000001"}`
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type stored struct {
	name      string
	subtype   string
	operation int
	delivery  int
	rows      [][]string
	// The session that has not had its last batch.
	session, batch int64
	arrived        [][]string
	finished       int64
	// lookalike keeps the audience from its deletion.
	lookalike bool
}

// answer is what Meta answers, with the code of its error when it has one.
type answer struct {
	status int
	body   string
	code   int32
}

// graph is an error of Meta's, whose text repeats what it should not.
func graph(status int, code int32, subcode int) answer {
	return answer{status: status, code: code, body: jsontest.Of(object{"error": object{
		"message": "Bad request " + token + " ann@example.com", "code": code, "error_subcode": subcode,
	}})}
}

// said is a successful answer of this text.
func said(body string) answer { return answer{status: http.StatusOK, body: body} }

// issue is the one that names the refusal, and says nothing of its text.
func (a answer) issue(kind v1.IssueKind) *v1.Issue { return &v1.Issue{Kind: kind, ErrorCode: a.code} }

// meta is the part of the Graph API that keeps custom audiences.
type meta struct {
	t         *testing.T
	made      int
	audiences map[string]*stored
	account   string
	// refusals answer a call; a status of 0 is a lost connection. lost carries the call out and loses the
	// answer. From the batch refusedFrom on, a refused upload is one after the batches before it.
	refusals    map[string]answer
	lost        map[string]bool
	refusedFrom int
	// before runs when a call comes in.
	before func(call string)
	// stall leaves a call without an answer until its request ends.
	stall func(call string) bool
	// upload answers a request of a batch instead of Meta, or carries it out and loses the answer.
	upload func(batch int) (refused *answer, lose bool)
	// cursor is where the page after the nth of a listing without an end starts.
	cursor func(page int) string
	calls  []string
	// batches are the sizes of the requests of the last session, and sessions their IDs.
	batches  []int
	sessions []int64
}

func newMeta(t *testing.T) *meta {
	return &meta{t: t, account: workingBody, audiences: map[string]*stored{}, refusals: map[string]answer{}, lost: map[string]bool{}}
}

var numbers = regexp.MustCompile("[0-9]+")

func (m *meta) RoundTrip(req *http.Request) (*http.Response, error) {
	path, versioned := strings.CutPrefix(req.URL.Path, "/v27.0")
	if req.URL.Scheme != "https" || req.URL.Host != "graph.facebook.com" || !versioned ||
		req.Header.Get("Authorization") != "Bearer "+token || strings.Contains(req.URL.String(), token) {
		m.calls = append(m.calls, "unexpected "+req.Method+" "+req.URL.Host)
		assert.Fail(m.t, "an unexpected request", "%s %s with the headers %v", req.Method, req.URL, req.Header)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	call := req.Method + " " + numbers.ReplaceAllString(path, "N")
	m.calls = append(m.calls, call)
	if m.before != nil {
		m.before(call)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	reply, refused := m.refusals[call]
	if refused && call == uploadCall && m.refusedFrom > 0 {
		refused = batchOf(req) >= m.refusedFrom
	}
	if m.stall != nil && m.stall(call) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	lose := false
	if call == uploadCall && m.upload != nil {
		var instead *answer
		if instead, lose = m.upload(batchOf(req)); instead != nil {
			reply, refused = *instead, true
		}
	}
	if !refused {
		reply = m.answer(req, path)
	}
	if reply.status == 0 || m.lost[call] || lose {
		return nil, errors.New("connection reset for " + token)
	}
	return &http.Response{
		StatusCode: reply.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
		Body: io.NopCloser(strings.NewReader(reply.body)), Request: req,
	}, nil
}

// batchOf is the batch_seq of a request of a session, whose body it leaves to be read again.
func batchOf(req *http.Request) int {
	var session struct {
		Batch int `json:"batch_seq"`
	}
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	form, _ := url.ParseQuery(string(body))
	_ = json.Unmarshal([]byte(form.Get("session")), &session)
	return session.Batch
}

func (m *meta) answer(req *http.Request, path string) answer {
	account := "/act_" + accountID
	switch {
	case req.Method == http.MethodGet && path == account:
		assert.Equal(m.t, url.Values{"fields": {"account_id,account_status,tos_accepted"}}, req.URL.Query())
		return said(m.account)
	case req.Method == http.MethodGet && path == account+"/customaudiences":
		return m.page(req.URL.Query())
	}
	if err := req.ParseForm(); err != nil {
		assert.Fail(m.t, "a form that cannot be read", err)
		return answer{status: http.StatusTeapot}
	}
	if req.Method == http.MethodPost && path == account+"/customaudiences" {
		name := req.PostForm.Get("name")
		assert.Equal(m.t, url.Values{"name": {name}, "subtype": {"CUSTOM"}, "customer_file_source": {"USER_PROVIDED_ONLY"}}, req.PostForm)
		return said(jsontest.Of(object{"id": m.add(name)}))
	}
	id, rest, _ := strings.Cut(path[1:], "/")
	held := m.audiences[id]
	if held == nil {
		return graph(http.StatusBadRequest, 100, 33)
	}
	switch {
	case req.Method == http.MethodGet && rest == "":
		assert.Equal(m.t, url.Values{"fields": {"operation_status,delivery_status"}}, req.URL.Query())
		return said(jsontest.Of(object{
			"id": id, "operation_status": object{"code": held.operation, "description": "text"}, "delivery_status": object{"code": held.delivery},
		}))
	case req.Method == http.MethodDelete && rest == "":
		if held.lookalike {
			return graph(http.StatusBadRequest, 2656, 0)
		}
		delete(m.audiences, id)
		return said(`{"success":true}`)
	case req.Method == http.MethodPost && rest == "usersreplace":
		return m.receive(id, held, req.PostForm)
	}
	assert.Fail(m.t, "an unknown request", "%s %s", req.Method, path)
	return answer{status: http.StatusTeapot}
}

func (m *meta) add(name string) string {
	m.made++
	id := strconv.Itoa(2000 + m.made)
	// A new audience has no people.
	m.audiences[id] = &stored{name: name, subtype: "CUSTOM", operation: 200, delivery: 300}
	return id
}

// page answers the audiences of the account, as many at a time as are asked for.
func (m *meta) page(query url.Values) answer {
	assert.Equal(m.t, "id,name,subtype", query.Get("fields"))
	if m.cursor != nil {
		page := m.count(listCall)
		if page > 200 {
			// The adapter asks without end.
			return answer{}
		}
		return said(jsontest.Of(object{"data": list{}, "paging": object{"cursors": object{"after": m.cursor(page)}, "next": "more"}}))
	}
	limit, _ := strconv.Atoi(query.Get("limit"))
	ids := slices.Sorted(maps.Keys(m.audiences))
	from, _ := strconv.Atoi(query.Get("after"))
	from = min(from, len(ids))
	to := min(from+limit, len(ids))
	data := lo.Map(ids[from:to], func(id string, _ int) any {
		return object{"id": id, "name": m.audiences[id].name, "subtype": m.audiences[id].subtype}
	})
	paging := object{"cursors": object{"after": strconv.Itoa(to)}}
	if to < len(ids) {
		next := url.URL{Scheme: "https", Host: "graph.facebook.com", Path: "/next", RawQuery: url.Values{"access_token": {token}}.Encode()}
		paging["next"] = next.String()
	}
	return said(jsontest.Of(object{"data": data, "paging": paging}))
}

func (m *meta) receive(id string, held *stored, form url.Values) answer {
	var session struct {
		ID    int64 `json:"session_id"`
		Batch int64 `json:"batch_seq"`
		Last  *bool `json:"last_batch_flag"`
		Total int   `json:"estimated_num_total"`
	}
	var payload struct {
		Schema []string
		Data   [][]string
	}
	if !assert.NoError(m.t, json.Unmarshal([]byte(form.Get("session")), &session)) ||
		!assert.NoError(m.t, json.Unmarshal([]byte(form.Get("payload")), &payload)) || !assert.NotNil(m.t, session.Last) {
		return answer{status: http.StatusTeapot}
	}
	assert.Equal(m.t, []string{"EMAIL", "PHONE"}, payload.Schema)
	assert.Positive(m.t, session.ID)
	assert.NotEmpty(m.t, payload.Data)
	assert.LessOrEqual(m.t, len(payload.Data), 10_000)
	// A batch that is sent again is taken once.
	if session.ID == held.finished || (session.ID == held.session && session.Batch == held.batch) {
		return said(jsontest.Of(object{"audience_id": id}))
	}
	switch {
	case session.Batch == 1:
		if held.session != 0 {
			return graph(http.StatusBadRequest, 2650, 1870145)
		}
		held.session, held.batch, held.arrived, held.operation = session.ID, 0, nil, 414
		m.batches, m.sessions = nil, append(m.sessions, session.ID)
	case session.ID != held.session:
		return graph(http.StatusBadRequest, 2650, 1870147)
	}
	held.batch++
	assert.Equal(m.t, held.batch, session.Batch)
	m.batches = append(m.batches, len(payload.Data))
	held.arrived = append(held.arrived, payload.Data...)
	if *session.Last {
		assert.Len(m.t, held.arrived, session.Total)
		m.commit(held)
	}
	return said(jsontest.Of(object{
		"audience_id": id, "session_id": strconv.FormatInt(session.ID, 10), "num_received": len(held.arrived), "num_invalid_entries": 0,
	}))
}

// commit is the end of a session, by its last batch or by Meta's timeout.
func (m *meta) commit(held *stored) {
	held.rows, held.finished, held.session, held.operation, held.delivery = held.arrived, held.session, 0, 200, 200
}

// only is the one audience that stands.
func (m *meta) only() *stored {
	m.t.Helper()
	require.Len(m.t, m.audiences, 1)
	for _, held := range m.audiences {
		return held
	}
	return nil
}

func (m *meta) count(call string) (count int) {
	for _, made := range m.calls {
		if made == call {
			count++
		}
	}
	return count
}

func TestMain(m *testing.M) {
	restore := metaads.Hurry(time.Millisecond, time.Minute)
	code := m.Run()
	restore()
	os.Exit(code)
}

// ads is an executor over a stand-in, with the settings of its account and the account the caller has saved.
type ads struct {
	t        *testing.T
	executor integrations.Executor
	meta     *meta
	settings map[string]string
	saved    string
}

func registryOf(t *testing.T, m *meta) *executor.Registry {
	t.Helper()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(metaads.New(&http.Client{Transport: m})))
	return registry
}

// embedded is for a test that the end of a gRPC call keeps from running over one.
func embedded(t *testing.T) *ads {
	t.Helper()
	m := newMeta(t)
	return &ads{t: t, executor: registryOf(t, m), meta: m, settings: credentials(), saved: accountID}
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, run func(t *testing.T, a *ads)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			a := embedded(t)
			if mode == "grpc" {
				a.executor = integrationstest.Remote(t, registryOf(t, a.meta))
			}
			run(t, a)
		})
	}
}

// eachOf runs every case as each does.
func eachOf(t *testing.T, cases map[string]func(t *testing.T, a *ads)) {
	t.Helper()
	for name, run := range cases {
		t.Run(name, func(t *testing.T) { each(t, run) })
	}
}

// same fails the test unless got is want in every field, so that got says nothing else either.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, cmp.Diff(want, got, protocmp.Transform()))
}

func credentials() map[string]string {
	return map[string]string{"adAccountId": "act_" + accountID, "accessToken": token}
}

func (a *ads) account(saved string) *v1.Account {
	return &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: saved, Access: integrations.ByCredentials(a.settings)}
}

func (a *ads) check(saved string) *v1.CheckConnectionResponse {
	a.t.Helper()
	response, err := a.executor.CheckConnection(a.t.Context(), &v1.CheckConnectionRequest{Account: a.account(saved)})
	require.NoError(a.t, err)
	return response
}

func TestTheCheckReadsTheAdAccount(t *testing.T) {
	const available, unknown, unavailable = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	edited := func(changes ...jsontest.Change) answer { return said(jsontest.Edit(t, workingBody, changes...)) }
	const terms = "/tos_accepted"
	for name, tc := range map[string]struct {
		answer answer
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"an account":               {said(workingBody), available, 0},
		"a grace period":           {edited(jsontest.Replace("/account_status", 9)), available, 0},
		"another account's answer": {edited(jsontest.Replace("/account_id", "2")), unknown, down},
		"no status":                {edited(jsontest.Remove("/account_status")), unknown, down},
		"no account":               {said(`{}`), unknown, down},
		"not JSON":                 {said(`<html>`), unknown, down},
		"a disabled account":       {edited(jsontest.Replace("/account_status", 2)), unavailable, setup},
		"a closed account":         {edited(jsontest.Replace("/account_status", 101)), unavailable, setup},
		"no terms":                 {edited(jsontest.Remove(terms)), unavailable, setup},
		"terms not accepted":       {edited(jsontest.Replace(terms, object{"custom_audience_tos": 0})), unavailable, setup},
		"other terms":              {edited(jsontest.Replace(terms, object{"web_custom_audience_tos": 1})), unavailable, setup},
		"an empty list of them":    {edited(jsontest.Replace(terms, list{})), unavailable, setup},
		"an app secret required":   {graph(400, 100, 0), unavailable, setup},
		"a bad token":              {graph(400, 190, 463), unavailable, invalid},
		"no permission":            {graph(403, 200, 0), unavailable, denied},
		"not its account":          {graph(400, 100, 33), unavailable, denied},
		"throttled":                {graph(400, 80004, 2446079), unknown, throttled},
		"refused for no reason":    {answer{status: 404}, unknown, rejected},
		"no answer":                {answer{}, unknown, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				if tc.answer.status == http.StatusOK {
					a.meta.account = tc.answer.body
				} else {
					a.meta.refusals[checkCall] = tc.answer
				}
				want := &v1.CheckConnectionResponse{Access: tc.access, AccountId: accountID}
				if tc.issue != 0 {
					want = &v1.CheckConnectionResponse{Access: tc.access, Issue: tc.answer.issue(tc.issue)}
				}
				for _, saved := range []string{"", accountID} {
					same(t, want, a.check(saved))
				}
				assert.Equal(t, []string{checkCall, checkCall}, a.meta.calls)
			})
		})
	}
}

// reachesNothing wants every operation to refuse the settings without a request, a check of the account checked too.
func (a *ads) reachesNothing(checked string) {
	a.t.Helper()
	refusal := &v1.Issue{Kind: invalid}
	same(a.t, &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: refusal}, a.check(checked))
	same(a.t, &v1.ReplaceAdAudienceResponse{ExternalId: "7", Issue: refusal}, a.replace("7", crowd(1)...))
	same(a.t, &v1.ReadAdAudienceResponse{Issue: refusal}, a.read("7"))
	same(a.t, &v1.DeleteAdAudienceResponse{Issue: refusal}, a.remove("7"))
	assert.Empty(a.t, a.meta.calls)
}

func TestSettingsThatNameNoAccountAskNothing(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		"none":              nil,
		"no token":          {"adAccountId": accountID},
		"no account":        {"accessToken": token},
		"an ID with a path": {"adAccountId": "act_1/../me", "accessToken": token},
		"an ID of a user":   {"adAccountId": "me", "accessToken": token},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				a.settings = settings
				// Only a check may name no saved account. Beside one, an ID that is none is that of another.
				a.reachesNothing("")
			})
		})
	}
}

func TestSettingsOfAnotherAccountThanTheSavedOneAskNothing(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		a.saved = "2"
		a.reachesNothing(a.saved)
	})
}

func TestEverySettingsVersionReachesTheAccount(t *testing.T) {
	integrationstest.SettingsVersions(t, registryOf(t, newMeta(t)), metaads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
		})
		require.NoError(t, err)
		same(t, &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: accountID}, response)
	})
}

// The executor keeps the error of an adapter to itself, so the adapter is asked here.
func TestTheErrorOfAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	m := newMeta(t)
	m.refusals[createCall] = said(jsontest.Of(object{"id": token}))
	_, err := metaads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
		Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName,
	}, listOf(crowd(1)...))
	require.EqualError(t, err, "invalid Meta response")
}

func TestAnAnswerThatIsNotJSONMayPass(t *testing.T) {
	each(t, func(t *testing.T, a *ads) {
		id := a.meta.add(audienceName)
		a.meta.refusals = map[string]answer{uploadCall: said(`<html>`), deleteCall: said(`<html>`)}
		refusal := &v1.Issue{Kind: down}
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, Issue: refusal}, a.replace(id, crowd(1)...))
		same(t, &v1.DeleteAdAudienceResponse{Issue: refusal}, a.remove(id))
	})
}

func TestAnAnswerWithoutWhatWasAskedIsNone(t *testing.T) {
	// The audience 2001 stands under another name.
	filling := func(a *ads) error {
		_, err := a.executor.ReplaceAdAudience(a.t.Context(), a.target("2001"), listOf(crowd(1)...))
		return err
	}
	making := func(a *ads) error {
		_, err := a.executor.ReplaceAdAudience(a.t.Context(), a.target(""), listOf(crowd(1)...))
		return err
	}
	deleting := func(a *ads) error {
		_, err := a.executor.DeleteAdAudience(a.t.Context(), &v1.DeleteAdAudienceRequest{Account: a.account(a.saved), ExternalId: "2001", Name: audienceName})
		return err
	}
	stranger := object{"id": token, "name": audienceName, "subtype": "CUSTOM"}
	for name, tc := range map[string]struct {
		call, body string
		run        func(a *ads) error
		calls      []string
	}{
		"an upload of no audience":     {uploadCall, `{}`, filling, []string{readCall, uploadCall}},
		"a deletion that says nothing": {deleteCall, `{}`, deleting, []string{deleteCall}},
		"a deletion that is denied":    {deleteCall, `{"success":false}`, deleting, []string{deleteCall}},
		"a making of no ID":            {createCall, `{}`, making, []string{listCall, createCall}},
		"a page of no list":            {listCall, `{}`, making, []string{listCall}},
		"a page whose list is null":    {listCall, `{"data":null}`, making, []string{listCall}},
		"a next page without a cursor": {listCall, `{"data":[],"paging":{"next":"more"}}`, making, []string{listCall}},
		"an audience of no usable ID":  {listCall, jsontest.Of(object{"data": list{stranger}}), making, []string{listCall}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, a *ads) {
				require.Equal(t, "2001", a.meta.add("Another"))
				a.meta.refusals[tc.call] = said(tc.body)
				require.ErrorContains(t, tc.run(a), "failed")
				assert.Equal(t, tc.calls, a.meta.calls)
			})
		})
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachOf(t, map[string]func(t *testing.T, a *ads){
		"before it is made": func(t *testing.T, a *ads) {
			ended, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := a.executor.ReadAdAudience(ended, a.readRequest("7"))
			require.ErrorIs(t, err, context.Canceled)
			assert.Empty(t, a.meta.calls)
		},
		"while Meta is asked": func(t *testing.T, a *ads) {
			ctx, cancel := context.WithCancel(t.Context())
			a.meta.stall = func(string) bool {
				cancel()
				return true
			}
			_, err := a.executor.ReadAdAudience(ctx, a.readRequest("7"))
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, []string{readCall}, a.meta.calls)
		},
	})
}
