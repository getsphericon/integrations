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
	"github.com/getsphericon/integrations/providers/metaads"
)

const (
	unspecified = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
	unsupported = v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	invalid     = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup       = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
	down        = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE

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

type answer struct {
	status int
	body   string
}

// graph is an error of Meta's, whose text repeats what it should not.
func graph(status, code, subcode int) answer {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": "Bad request " + token + " ann@example.com", "code": code, "error_subcode": subcode,
	}})
	return answer{status, string(body)}
}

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
	if req.URL.Scheme != "https" || req.URL.Host != "graph.facebook.com" || req.Header.Get("Authorization") != "Bearer "+token ||
		strings.Contains(req.URL.String(), token) {
		m.t.Errorf("a request to %s with %q", req.URL, req.Header.Get("Authorization"))
	}
	path, versioned := strings.CutPrefix(req.URL.Path, "/v27.0")
	if !versioned {
		m.t.Errorf("a request to %s", req.URL.Path)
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

func ok(value any) answer {
	body, _ := json.Marshal(value)
	return answer{http.StatusOK, string(body)}
}

func (m *meta) answer(req *http.Request, path string) answer {
	account := "/act_" + accountID
	switch {
	case req.Method == http.MethodGet && path == account:
		if fields := req.URL.Query().Get("fields"); fields != "account_id,account_status,tos_accepted" {
			m.t.Errorf("asks for the fields %q", fields)
		}
		return answer{http.StatusOK, m.account}
	case req.Method == http.MethodGet && path == account+"/customaudiences":
		return m.page(req.URL.Query())
	}
	if err := req.ParseForm(); err != nil {
		m.t.Error(err)
	}
	if req.Method == http.MethodPost && path == account+"/customaudiences" {
		if req.PostForm.Get("subtype") != "CUSTOM" || req.PostForm.Get("customer_file_source") != "USER_PROVIDED_ONLY" {
			m.t.Errorf("makes an audience of %v", req.PostForm)
		}
		return ok(map[string]any{"id": m.add(req.PostForm.Get("name"))})
	}
	id, rest, _ := strings.Cut(path[1:], "/")
	held := m.audiences[id]
	if held == nil {
		return graph(http.StatusBadRequest, 100, 33)
	}
	switch {
	case req.Method == http.MethodGet && rest == "":
		return ok(map[string]any{
			"id": id, "operation_status": map[string]any{"code": held.operation, "description": "text"},
			"delivery_status": map[string]any{"code": held.delivery},
		})
	case req.Method == http.MethodDelete && rest == "":
		if held.lookalike {
			return graph(http.StatusBadRequest, 2656, 0)
		}
		delete(m.audiences, id)
		return ok(map[string]any{"success": true})
	case req.Method == http.MethodPost && rest == "usersreplace":
		return m.receive(id, held, req.PostForm)
	}
	m.t.Errorf("an unknown request: %s %s", req.Method, path)
	return answer{status: http.StatusTeapot}
}

func (m *meta) add(name string) string {
	m.made++
	id := strconv.Itoa(2000 + m.made)
	// A new audience has no people.
	m.audiences[id] = &stored{name: name, subtype: "CUSTOM", operation: 200, delivery: 300}
	return id
}

// page answers the audiences of the account, at most two hundred at a time whatever is asked for.
func (m *meta) page(query url.Values) answer {
	if query.Get("fields") != "id,name,subtype" {
		m.t.Errorf("asks for the fields %q", query.Get("fields"))
	}
	limit, _ := strconv.Atoi(query.Get("limit"))
	ids := slices.Sorted(maps.Keys(m.audiences))
	from, _ := strconv.Atoi(query.Get("after"))
	to := min(from+limit, len(ids))
	data := []map[string]any{}
	for _, id := range ids[from:to] {
		data = append(data, map[string]any{"id": id, "name": m.audiences[id].name, "subtype": m.audiences[id].subtype})
	}
	paging := map[string]any{"cursors": map[string]any{"after": strconv.Itoa(to)}}
	if to < len(ids) {
		paging["next"] = "https://graph.facebook.com/next?access_token=" + token
	}
	return ok(map[string]any{"data": data, "paging": paging})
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
	if json.Unmarshal([]byte(form.Get("session")), &session) != nil || json.Unmarshal([]byte(form.Get("payload")), &payload) != nil {
		m.t.Fatalf("cannot read %.200s", form.Encode())
	}
	if !slices.Equal(payload.Schema, []string{"EMAIL", "PHONE"}) || session.ID <= 0 || session.Last == nil ||
		len(payload.Data) == 0 || len(payload.Data) > 10_000 {
		m.t.Errorf("a batch of %d rows of %v in the session %+v", len(payload.Data), payload.Schema, session)
	}
	// A batch that is sent again is taken once.
	if session.ID == held.finished || (session.ID == held.session && session.Batch == held.batch) {
		return ok(map[string]any{"audience_id": id})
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
	if held.batch++; session.Batch != held.batch {
		m.t.Errorf("batch %d after %d", session.Batch, held.batch-1)
	}
	m.batches = append(m.batches, len(payload.Data))
	held.arrived = append(held.arrived, payload.Data...)
	if *session.Last {
		if session.Total != len(held.arrived) {
			m.t.Errorf("announced %d rows and sent %d", session.Total, len(held.arrived))
		}
		m.commit(held)
	}
	return ok(map[string]any{"audience_id": id, "session_id": strconv.FormatInt(session.ID, 10), "num_received": len(held.arrived), "num_invalid_entries": 0})
}

// commit is the end of a session, by its last batch or by Meta's timeout.
func (m *meta) commit(held *stored) {
	held.rows, held.finished, held.session, held.operation, held.delivery = held.arrived, held.session, 0, 200, 200
}

// only is the one audience that stands.
func (m *meta) only() *stored {
	m.t.Helper()
	if len(m.audiences) != 1 {
		m.t.Fatalf("%d audiences stand", len(m.audiences))
	}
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

type adExecutor interface {
	integrations.AdAudienceExecutor
	integrations.ConnectionChecker
}

func TestMain(m *testing.M) {
	restore := metaads.Hurry(time.Millisecond, time.Minute)
	code := m.Run()
	restore()
	os.Exit(code)
}

func eachMeta(t *testing.T, run func(t *testing.T, executor adExecutor, m *meta)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			m := newMeta(t)
			registry := executor.NewRegistry()
			if err := registry.Register(metaads.New(&http.Client{Transport: m})); err != nil {
				t.Fatal(err)
			}
			var called adExecutor = registry
			if remote {
				called = integrationstest.Remote(t, registry).(adExecutor)
			}
			run(t, called, m)
		})
	}
}

func credentials() map[string]string {
	return map[string]string{"adAccountId": "act_" + accountID, "accessToken": token}
}

func check(t *testing.T, executor adExecutor, settings map[string]string, saved string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: saved, Access: integrations.ByCredentials(settings)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestTheCheckReadsTheAdAccount(t *testing.T) {
	const available, unknown, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	account := func(status int, terms string) string {
		return `{"account_id":"` + accountID + `","account_status":` + strconv.Itoa(status) + terms + `}`
	}
	const accepted = `,"tos_accepted":{"custom_audience_tos":1}`
	for name, tc := range map[string]struct {
		account string
		refusal *answer
		saved   string
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"a new connection":         {workingBody, nil, "", available, unspecified},
		"the saved account":        {workingBody, nil, accountID, available, unspecified},
		"another account":          {workingBody, nil, "2", refused, invalid},
		"a grace period":           {account(9, accepted), nil, "", available, unspecified},
		"another account's answer": {`{"account_id":"2","account_status":1` + accepted + `}`, nil, "", unknown, down},
		"an app secret required":   {"", new(graph(400, 100, 0)), "", refused, setup},
		"a disabled account":       {account(2, accepted), nil, "", refused, setup},
		"a closed account":         {account(101, accepted), nil, "", refused, setup},
		"no terms":                 {account(1, ""), nil, "", refused, setup},
		"terms not accepted":       {account(1, `,"tos_accepted":{"custom_audience_tos":0}`), nil, "", refused, setup},
		"other terms":              {account(1, `,"tos_accepted":{"web_custom_audience_tos":1}`), nil, "", refused, setup},
		"an empty list of them":    {account(1, `,"tos_accepted":[]`), nil, "", refused, setup},
		"a bad token":              {"", new(graph(400, 190, 463)), "", refused, invalid},
		"no permission":            {"", new(graph(403, 200, 0)), "", refused, denied},
		"not its account":          {"", new(graph(400, 100, 33)), "", refused, denied},
		"throttled":                {"", new(graph(400, 80004, 2446079)), "", unknown, throttled},
		"no answer":                {"", &answer{}, "", unknown, down},
		"no account":               {`{}`, nil, "", unknown, down},
		"not JSON":                 {`<html>`, nil, "", unknown, down},
	} {
		t.Run(name, func(t *testing.T) {
			eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
				m.account = tc.account
				if tc.refusal != nil {
					m.refusals[checkCall] = *tc.refusal
				}
				response := check(t, executor, credentials(), tc.saved)
				if response.GetAccess() != tc.access || response.GetIssue().GetKind() != tc.issue {
					t.Fatalf("answer = %v", response)
				}
				if tc.access == available && response.GetAccountId() != accountID {
					t.Fatalf("account = %v", response)
				}
			})
		})
	}
}

func TestSettingsThatNameNoAccountAskNothing(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		for _, settings := range []map[string]string{
			nil, {"adAccountId": accountID}, {"accessToken": token},
			{"adAccountId": "act_1/../me", "accessToken": token}, {"adAccountId": "me", "accessToken": token},
		} {
			if response := check(t, executor, settings, ""); response.GetIssue().GetKind() != invalid {
				t.Errorf("%v answers %v", settings, response)
			}
		}
		if len(m.calls) != 0 {
			t.Errorf("asked %v", m.calls)
		}
	})
}

func TestEverySettingsVersionReachesTheAccount(t *testing.T) {
	registry := executor.NewRegistry()
	m := newMeta(t)
	if err := registry.Register(metaads.New(&http.Client{Transport: m})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, metaads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
		})
		if err != nil || response.GetAccountId() != accountID {
			t.Errorf("answers %v, %v", response, err)
		}
	})
}

func TestAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	m := newMeta(t)
	m.refusals[createCall] = answer{200, `{"id":"` + token + `"}`}
	adapter := metaads.New(&http.Client{Transport: m})
	_, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...))
	if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "example.com") {
		t.Fatalf("error = %v", err)
	}
	id := m.add(audienceName)
	// An answer that is not JSON may pass, and one that says nothing of what was asked is not one of Meta's.
	m.refusals[uploadCall], m.refusals[deleteCall] = answer{200, `<html>`}, answer{200, `<html>`}
	if response, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName}, list(crowd(1)...)); err != nil || response.GetIssue().GetKind() != down {
		t.Errorf("answers %v, %v", response, err)
	}
	if response, err := adapter.AdAudiences.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}); err != nil || response.GetIssue().GetKind() != down {
		t.Errorf("answers %v, %v", response, err)
	}
	m.refusals[uploadCall], m.refusals[deleteCall] = answer{200, `{}`}, answer{200, `{}`}
	if _, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName}, list(crowd(1)...)); err == nil {
		t.Error("an upload of no audience is a success")
	}
	if _, err := adapter.AdAudiences.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, ExternalId: id}); err == nil {
		t.Error("an unconfirmed deletion is one")
	}
	m.refusals[listCall] = answer{200, `{}`}
	if _, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...)); err == nil {
		t.Error("a page of no list is read")
	}
	m.refusals[listCall] = answer{200, `{"data":[],"paging":{"next":"more"}}`}
	if _, err := adapter.AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...)); err == nil {
		t.Error("a next page without a cursor is read")
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachMeta(t, func(t *testing.T, executor adExecutor, m *meta) {
		id := m.add(audienceName)
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{
			Account: &v1.Account{ProviderId: metaads.ID, SettingsVersion: metaads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())}, ExternalId: id, Name: audienceName,
		}); err == nil {
			t.Error("has an answer")
		}
	})
}
