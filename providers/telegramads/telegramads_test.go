package telegramads_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/telegramads"
)

const (
	unspecified = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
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
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	accountID    = "example-account"
	token        = "example-token"
	audienceName = "Buyers fixture"

	checkCall  = "getCurrentAccount"
	listCall   = "getAudiencesList"
	readCall   = "getAudiencesById"
	createCall = "createAudience"
	editCall   = "editAudience"
	deleteCall = "deleteAudience"
)

type stored struct {
	title  string
	phones map[string]bool
	ads    int
	// noCount leaves ads_count out of the answers.
	noCount bool
}

type answer struct {
	status int
	body   string
}

// code is a failure of Telegram's, with the status 200 it answers most of them with.
func code(name string) answer { return answer{http.StatusOK, `{"ok":false,"error":"` + name + `"}`} }

func ok(result any) answer {
	body, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	return answer{http.StatusOK, string(body)}
}

type request struct {
	AudienceID  int64    `json:"audience_id"`
	AudienceIDs []int64  `json:"audience_ids"`
	Title       *string  `json:"title"`
	Add         []string `json:"add_phones"`
	Reset       bool     `json:"reset_phones"`
	Key         string   `json:"idempotency_key"`
	Offset      int      `json:"offset"`
	Limit       int      `json:"limit"`
}

// telegram is the part of the Telegram Ads API that keeps audiences.
type telegram struct {
	t         *testing.T
	made      int64
	audiences map[int64]*stored
	keys      map[string]int64
	// refusals answer a call; a status of 0 is a lost connection. lost carries the call out and loses the
	// answer.
	refusals map[string]answer
	lost     map[string]bool
	// edit answers a request of a batch instead of Telegram, or carries it out and loses the answer. Batches
	// are counted from the last one that reset the audience, and a request sent again is the same batch.
	edit func(batch int) (refused *answer, lose bool)
	// deleting runs when a deletion comes in.
	deleting func()
	// created are the sizes of the creations.
	created []int
	// stall leaves a call without an answer until its request ends.
	stall func(call string) bool
	// pageSize is the most audiences one answer of the list holds, 0 for all.
	pageSize int
	calls    []string
	// batches are the sizes of the requests of the last replacement that were carried out, and keysSent the
	// idempotency keys.
	batches  []int
	batch    int
	lastEdit string
	keysSent []string
}

func newTelegram(t *testing.T) *telegram {
	return &telegram{t: t, audiences: map[int64]*stored{}, keys: map[string]int64{}, refusals: map[string]answer{}, lost: map[string]bool{}}
}

func (m *telegram) RoundTrip(req *http.Request) (*http.Response, error) {
	call, found := strings.CutPrefix(req.URL.String(), "https://promoteapi.telegram.org/")
	if !found || req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer "+token ||
		req.Header.Get("Content-Type") != "application/json" || strings.Contains(req.URL.String(), token) {
		m.t.Errorf("a request %s %s", req.Method, req.URL)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var params request
	if err := json.Unmarshal(body, &params); err != nil {
		m.t.Errorf("cannot read %.200s", body)
	}
	m.calls = append(m.calls, call)
	if call == deleteCall && m.deleting != nil {
		m.deleting()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if m.stall != nil && m.stall(call) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	reply, refused := m.refusals[call]
	lose := m.lost[call]
	if call == editCall {
		switch {
		case params.Reset:
			m.batch = 1
		case string(body) != m.lastEdit:
			m.batch++
		}
		m.lastEdit = string(body)
	}
	if call == editCall && m.edit != nil {
		if instead, lost := m.edit(m.batch); instead != nil {
			reply, refused = *instead, true
		} else {
			lose = lose || lost
		}
	}
	if !refused {
		reply = m.answer(call, params)
	}
	if reply.status == 0 || lose {
		return nil, errors.New("connection reset for " + token)
	}
	return &http.Response{
		StatusCode: reply.status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}, "Retry-After": {"7"}},
		Body: io.NopCloser(strings.NewReader(reply.body)), Request: req,
	}, nil
}

func (m *telegram) view(id int64) map[string]any {
	held := m.audiences[id]
	// Telegram counts few numbers as 50.
	size := len(held.phones)
	if size > 0 && size < 100 {
		size = 50
	}
	view := map[string]any{"audience_id": id, "title": held.title, "size": size}
	if !held.noCount {
		view["ads_count"] = held.ads
	}
	return view
}

func (m *telegram) answer(call string, params request) answer {
	switch call {
	case checkCall:
		return ok(map[string]any{"account_id": accountID, "title": "Example", "currency": "EUR"})
	case listCall:
		ids := slices.Sorted(maps.Keys(m.audiences))
		from, to := min(params.Offset, len(ids)), len(ids)
		for _, size := range []int{params.Limit, m.pageSize} {
			if size > 0 {
				to = min(to, from+size)
			}
		}
		items := []any{}
		for _, id := range ids[from:to] {
			items = append(items, m.view(id))
		}
		return ok(map[string]any{"total_count": len(ids), "audiences": items})
	case readCall:
		items := []any{}
		for _, id := range params.AudienceIDs {
			if m.audiences[id] != nil {
				items = append(items, m.view(id))
			}
		}
		return ok(items)
	case createCall:
		if params.Title == nil || *params.Title == "" || len(*params.Title) > 64 || !utf8.ValidString(*params.Title) ||
			len(params.Add) == 0 || len(params.Add) > 10_000 || params.Key == "" || len(params.Key) > 128 {
			m.t.Errorf("makes an audience of %+v", params)
			return code("AUDIENCE_TITLE_INVALID")
		}
		m.keysSent = append(m.keysSent, params.Key)
		id, seen := m.keys[params.Key]
		if !seen {
			id = m.add(*params.Title)
			m.created = append(m.created, len(params.Add))
			for _, phone := range params.Add {
				m.audiences[id].phones[phone] = true
			}
			m.keys[params.Key] = id
		}
		return ok(m.view(id))
	case editCall:
		held := m.audiences[params.AudienceID]
		if held == nil {
			return code("AUDIENCE_ID_INVALID")
		}
		if len(params.Add) > 10_000 || params.Title != nil {
			m.t.Errorf("edits with %d numbers and the title %v", len(params.Add), params.Title)
		}
		if params.Reset {
			held.phones = map[string]bool{}
			m.batches = nil
		}
		for _, phone := range params.Add {
			held.phones[phone] = true
		}
		m.batches = append(m.batches, len(params.Add))
		return ok(m.view(params.AudienceID))
	case deleteCall:
		held := m.audiences[params.AudienceID]
		switch {
		case held == nil:
			return code("AUDIENCE_ID_INVALID")
		case held.ads > 0:
			return code("SOME_UNKNOWN_CODE")
		}
		delete(m.audiences, params.AudienceID)
		return ok(true)
	}
	m.t.Errorf("an unknown method %s", call)
	return answer{status: http.StatusTeapot}
}

func (m *telegram) add(title string) int64 {
	m.made++
	id := 2000 + m.made
	m.audiences[id] = &stored{title: title, phones: map[string]bool{}}
	return id
}

// only is the one audience that stands.
func (m *telegram) only() *stored {
	m.t.Helper()
	if len(m.audiences) != 1 {
		m.t.Fatalf("%d audiences stand", len(m.audiences))
	}
	for _, held := range m.audiences {
		return held
	}
	return nil
}

func (m *telegram) count(call string) (count int) {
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
	restore := telegramads.Hurry(time.Millisecond, time.Millisecond, time.Minute)
	code := m.Run()
	restore()
	os.Exit(code)
}

func eachTelegram(t *testing.T, run func(t *testing.T, executor adExecutor, m *telegram)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			m := newTelegram(t)
			registry := executor.NewRegistry()
			if err := registry.Register(telegramads.New(&http.Client{Transport: m})); err != nil {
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

func credentials() map[string]string { return map[string]string{"accessToken": token} }

func check(t *testing.T, executor adExecutor, settings map[string]string, saved string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: saved, Access: integrations.ByCredentials(settings)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestTheCheckReadsTheAccountAndItsAudiences(t *testing.T) {
	const available, unknown, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	for name, tc := range map[string]struct {
		call   string
		answer *answer
		saved  string
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"a new connection":    {"", nil, "", available, unspecified},
		"the saved account":   {"", nil, accountID, available, unspecified},
		"another account":     {"", nil, "other", refused, invalid},
		"a bad token":         {checkCall, new(code("ACCESS_TOKEN_INVALID")), "", refused, invalid},
		"no token taken":      {checkCall, new(code("ACCESS_TOKEN_REQUIRED")), "", refused, invalid},
		"unauthorized":        {checkCall, &answer{status: 401}, "", refused, invalid},
		"no audiences":        {listCall, new(code("RETARGETING_DISABLED")), "", refused, setup},
		"no access":           {listCall, new(code("ACCESS_DENIED")), "", refused, denied},
		"a flood wait":        {checkCall, new(code("FLOOD_WAIT_3")), "", unknown, throttled},
		"too many":            {listCall, &answer{status: 429}, "", unknown, throttled},
		"down":                {listCall, &answer{502, "<html>"}, "", unknown, down},
		"no answer":           {checkCall, &answer{}, "", unknown, down},
		"not JSON":            {checkCall, &answer{200, "<html>"}, "", unknown, down},
		"no account":          {checkCall, new(ok(map[string]any{})), "", unknown, down},
		"no list":             {listCall, new(ok(map[string]any{})), "", unknown, down},
		"an unknown code":     {checkCall, new(code("SOMETHING_ODD")), "", unknown, down},
		"a code of a request": {listCall, new(code("LIMIT_INVALID")), "", unknown, rejected},
		"a missing parameter": {listCall, new(code("LIMIT_REQUIRED")), "", unknown, rejected},
		"too long":            {listCall, new(code("LIMIT_TOO_LONG")), "", unknown, rejected},
		"too short":           {listCall, new(code("LIMIT_TOO_SHORT")), "", unknown, rejected},
		"empty":               {listCall, new(code("LIMIT_EMPTY")), "", unknown, rejected},
		"not a main account":  {checkCall, new(code("MAIN_ACCOUNT_REQUIRED")), "", refused, denied},
		"forbidden":           {checkCall, &answer{status: 403}, "", refused, denied},
		"no total":            {listCall, new(ok(map[string]any{"audiences": []any{}})), "", unknown, down},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				if tc.answer != nil {
					m.refusals[tc.call] = *tc.answer
				}
				response := check(t, executor, credentials(), tc.saved)
				if response.GetAccess() != tc.access || response.GetIssue().GetKind() != tc.issue {
					t.Fatalf("answer = %v", response)
				}
				if tc.access == available && (response.GetAccountId() != accountID || m.count(listCall) != 1) {
					t.Fatalf("account = %v after %v", response, m.calls)
				}
			})
		})
	}
}

func TestOnlyAnEmptyListIsTooSmall(t *testing.T) {
	if minimum := telegramads.New(nil).Manifest.GetAdAudiences().GetMinimumMembers(); minimum != 1 {
		t.Errorf("minimum = %d", minimum)
	}
}

func TestSettingsWithoutATokenAskNothing(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		if response := check(t, executor, nil, ""); response.GetIssue().GetKind() != invalid {
			t.Errorf("answers %v", response)
		}
		if len(m.calls) != 0 {
			t.Errorf("asked %v", m.calls)
		}
	})
}

func TestEverySettingsVersionReachesTheAccount(t *testing.T) {
	registry := executor.NewRegistry()
	m := newTelegram(t)
	if err := registry.Register(telegramads.New(&http.Client{Transport: m})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, telegramads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: telegramads.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
		})
		if err != nil || response.GetAccountId() != accountID {
			t.Errorf("answers %v, %v", response, err)
		}
	})
}

func TestAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	secret := token + " +14155550100 " + strings.Repeat("A", 1000)
	for _, reply := range []answer{{200, `{"ok":true,"result":"` + secret + `"}`}, {200, `<html>` + secret}} {
		m := newTelegram(t)
		m.refusals[createCall] = reply
		response, err := telegramads.New(&http.Client{Transport: m}).AdAudiences.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: &v1.Account{Access: integrations.ByCredentials(credentials())}, Name: audienceName}, list(crowd(1)...))
		if said := response.String(); err != nil || response.GetIssue().GetKind() != down || strings.Contains(said, token) || strings.Contains(said, "4155550100") {
			t.Errorf("answers %v, %v", response, err)
		}
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{
			Account: &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: accountID, Access: integrations.ByCredentials(credentials())}, ExternalId: "1", Name: audienceName,
		}); err == nil {
			t.Error("has an answer")
		}
	})
}
