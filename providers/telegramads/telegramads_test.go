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
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/telegramads"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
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

	unstated   = v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED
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

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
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
func code(name string) answer { return failure(http.StatusOK, name) }

func failure(status int, code string) answer {
	return answer{status, jsontest.Of(object{"ok": false, "error": code})}
}

func ok(result any) answer {
	return answer{http.StatusOK, jsontest.Of(object{"ok": true, "result": result})}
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
		m.calls = append(m.calls, "unexpected "+req.Method+" "+req.URL.Host)
		assert.Fail(m.t, "an unexpected request", "%s %s", req.Method, req.URL)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var params request
	if err := json.Unmarshal(body, &params); err != nil {
		assert.Fail(m.t, "an unreadable body", "%v: %.200s", err, body)
		return nil, err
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

func (m *telegram) view(id int64) object {
	held := m.audiences[id]
	// Telegram counts few numbers as 50.
	size := len(held.phones)
	if size > 0 && size < 100 {
		size = 50
	}
	view := object{"audience_id": id, "title": held.title, "size": size}
	if !held.noCount {
		view["ads_count"] = held.ads
	}
	return view
}

func (m *telegram) answer(call string, params request) answer {
	switch call {
	case checkCall:
		return ok(object{"account_id": accountID, "title": "Example", "currency": "EUR"})
	case listCall:
		ids := slices.Sorted(maps.Keys(m.audiences))
		from, to := min(params.Offset, len(ids)), len(ids)
		for _, size := range []int{params.Limit, m.pageSize} {
			if size > 0 {
				to = min(to, from+size)
			}
		}
		items := lo.Map(ids[from:to], func(id int64, _ int) object { return m.view(id) })
		return ok(object{"total_count": len(ids), "audiences": items})
	case readCall:
		items := lo.FilterMap(params.AudienceIDs, func(id int64, _ int) (object, bool) {
			if m.audiences[id] == nil {
				return nil, false
			}
			return m.view(id), true
		})
		return ok(items)
	case createCall:
		title := ""
		if params.Title != nil {
			title = *params.Title
		}
		assert.NotEmpty(m.t, title)
		assert.LessOrEqual(m.t, len(title), 64)
		assert.True(m.t, utf8.ValidString(title), title)
		assert.NotEmpty(m.t, params.Add)
		assert.LessOrEqual(m.t, len(params.Add), 10_000)
		assert.NotEmpty(m.t, params.Key)
		assert.LessOrEqual(m.t, len(params.Key), 128)
		m.keysSent = append(m.keysSent, params.Key)
		id, seen := m.keys[params.Key]
		if !seen {
			id = m.add(title)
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
		assert.LessOrEqual(m.t, len(params.Add), 10_000)
		if params.Add != nil {
			assert.NotEmpty(m.t, params.Add)
		}
		assert.Nil(m.t, params.Title)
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
	assert.Fail(m.t, "an unknown method", call)
	return answer{status: http.StatusTeapot}
}

func (m *telegram) add(title string) int64 {
	m.made++
	id := 2000 + m.made
	m.audiences[id] = &stored{title: title, phones: map[string]bool{}}
	return id
}

// only is the one audience that stands.
func (m *telegram) only(t *testing.T) *stored {
	t.Helper()
	require.Len(t, m.audiences, 1)
	return slices.Collect(maps.Values(m.audiences))[0]
}

// stored is the audience of an ID, which stands.
func (m *telegram) stored(t *testing.T, id string) *stored {
	t.Helper()
	number, err := strconv.ParseInt(id, 10, 64)
	require.NoError(t, err)
	require.Contains(t, m.audiences, number)
	return m.audiences[number]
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
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			m := newTelegram(t)
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(telegramads.New(&http.Client{Transport: m})))
			var called adExecutor = registry
			if mode == "grpc" {
				called = integrationstest.Remote(t, registry)
			}
			run(t, called, m)
		})
	}
}

func account(id string, settings map[string]string) *v1.Account {
	return &v1.Account{ProviderId: telegramads.ID, SettingsVersion: telegramads.SettingsVersion, Id: id, Access: integrations.ByCredentials(settings)}
}

func credentials() map[string]string { return map[string]string{"accessToken": token} }

// issueOf is an issue of a kind, nil for none, with the seconds it asks to wait, 0 when it names none.
func issueOf(kind v1.IssueKind, wait int64) *v1.Issue {
	if kind == unspecified {
		return nil
	}
	issue := &v1.Issue{Kind: kind}
	if wait != 0 {
		issue.RetryAfter = &durationpb.Duration{Seconds: wait}
	}
	return issue
}

func check(t *testing.T, executor adExecutor, settings map[string]string, saved string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(saved, settings)})
	require.NoError(t, err)
	return response
}

func TestTheCheckReadsTheAccountAndItsAudiences(t *testing.T) {
	const available, unknown, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	// Every answer asks to wait for 7 seconds in its header.
	const header = 7
	for name, tc := range map[string]struct {
		call   string
		answer *answer
		saved  string
		access v1.CheckState
		issue  v1.IssueKind
		wait   int64
	}{
		"a new connection":    {"", nil, "", available, unspecified, 0},
		"the saved account":   {"", nil, accountID, available, unspecified, 0},
		"another account":     {"", nil, "other", refused, invalid, 0},
		"a bad token":         {checkCall, new(code("ACCESS_TOKEN_INVALID")), "", refused, invalid, header},
		"no token taken":      {checkCall, new(code("ACCESS_TOKEN_REQUIRED")), "", refused, invalid, header},
		"unauthorized":        {checkCall, &answer{status: 401}, "", refused, invalid, header},
		"no audiences":        {listCall, new(code("RETARGETING_DISABLED")), "", refused, setup, header},
		"no access":           {listCall, new(code("ACCESS_DENIED")), "", refused, denied, header},
		"access forbidden":    {listCall, new(code("ACCESS_FORBIDDEN")), "", refused, denied, header},
		"a flood wait":        {checkCall, new(code("FLOOD_WAIT_3")), "", unknown, throttled, 3},
		"a wait of no length": {checkCall, new(code("FLOOD_WAIT_soon")), "", unknown, throttled, header},
		"a wait past numbers": {checkCall, new(code("FLOOD_WAIT_99999999999999999999")), "", unknown, throttled, header},
		"a wait of zero":      {checkCall, new(code("FLOOD_WAIT_0")), "", unknown, throttled, header},
		"too many":            {listCall, &answer{status: 429}, "", unknown, throttled, header},
		"down":                {listCall, &answer{502, "<html>"}, "", unknown, down, header},
		"down, a saved one":   {checkCall, &answer{502, "<html>"}, accountID, unknown, down, header},
		"no answer":           {checkCall, &answer{}, "", unknown, down, 0},
		"not JSON":            {checkCall, &answer{200, "<html>"}, "", unknown, down, header},
		"a failure unnamed":   {checkCall, &answer{200, `{"ok":false}`}, "", unknown, down, header},
		"no account":          {checkCall, new(ok(object{})), "", unknown, down, 0},
		"an account too long": {checkCall, new(ok(object{"account_id": strings.Repeat("a", 129)})), "", unknown, down, 0},
		"no list":             {listCall, new(ok(object{})), "", unknown, down, 0},
		"a list of null":      {listCall, new(ok(object{"total_count": 1, "audiences": nil})), "", unknown, down, 0},
		"an unknown code":     {checkCall, new(code("SOMETHING_ODD")), "", unknown, down, header},
		"a code of a request": {listCall, new(code("LIMIT_INVALID")), "", unknown, rejected, header},
		"a missing parameter": {listCall, new(code("LIMIT_REQUIRED")), "", unknown, rejected, header},
		"too long":            {listCall, new(code("LIMIT_TOO_LONG")), "", unknown, rejected, header},
		"too short":           {listCall, new(code("LIMIT_TOO_SHORT")), "", unknown, rejected, header},
		"empty":               {listCall, new(code("LIMIT_EMPTY")), "", unknown, rejected, header},
		"not a main account":  {checkCall, new(code("MAIN_ACCOUNT_REQUIRED")), "", refused, denied, header},
		"forbidden":           {checkCall, &answer{status: 403}, "", refused, denied, header},
		"no total":            {listCall, new(ok(object{"audiences": list{}})), "", unknown, down, 0},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				if tc.answer != nil {
					m.refusals[tc.call] = *tc.answer
				}
				want := &v1.CheckConnectionResponse{Access: tc.access, Issue: issueOf(tc.issue, tc.wait)}
				calls := []string{checkCall}
				if tc.access == available {
					want.AccountId = accountID
				}
				if tc.access == available || tc.call == listCall {
					calls = append(calls, listCall)
				}
				assert.Empty(t, cmp.Diff(want, check(t, executor, credentials(), tc.saved), protocmp.Transform()))
				assert.Equal(t, calls, m.calls)
			})
		})
	}
}

func TestOnlyAnEmptyListIsTooSmall(t *testing.T) {
	assert.EqualValues(t, 1, telegramads.New(nil).Manifest.GetAdAudiences().GetMinimumMembers())
}

func TestSettingsWithoutATokenAskNothing(t *testing.T) {
	refused := issueOf(invalid, 0)
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty token": {"accessToken": ""}} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				account := account(accountID, settings)
				checked := check(t, executor, settings, "")
				assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: refused}, checked, protocmp.Transform()))
				replaced, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{Account: account, ExternalId: "7", Name: audienceName}, listOf(crowd(1)...))
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(&v1.ReplaceAdAudienceResponse{ExternalId: "7", Issue: refused}, replaced, protocmp.Transform()))
				reading, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Account: account, ExternalId: "7", Name: audienceName})
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(&v1.ReadAdAudienceResponse{Issue: refused}, reading, protocmp.Transform()))
				deleted, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Account: account, ExternalId: "7", Name: audienceName})
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(&v1.DeleteAdAudienceResponse{Issue: refused}, deleted, protocmp.Transform()))
				assert.Empty(t, m.calls)
			})
		})
	}
}

func TestEverySettingsVersionReachesTheAccount(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(telegramads.New(&http.Client{Transport: newTelegram(t)})))
	integrationstest.SettingsVersions(t, registry, telegramads.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		saved := account("", example.Account)
		saved.SettingsVersion = version
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: saved})
		require.NoError(t, err)
		assert.Equal(t, accountID, response.GetAccountId())
	})
}

func TestAnAnswerThatCannotBeReadSaysNothingOfTheRequest(t *testing.T) {
	secret := token + " +14155550100 " + strings.Repeat("A", 1000)
	for name, reply := range map[string]answer{
		"another form": ok(secret), "a page": {200, "<html>" + secret}, "a refusal": failure(400, secret),
		// The error of the connection names the token.
		"no answer": {},
	} {
		t.Run(name, func(t *testing.T) {
			eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
				m.refusals[createCall] = reply
				response := replace(t, executor, "", crowd(1)...)
				assert.Equal(t, down, response.GetIssue().GetKind())
				assert.NotContains(t, response.String(), token)
				assert.NotContains(t, response.String(), "4155550100")
			})
		})
	}
}

func TestACallPastItsDeadlineHasNoAnswer(t *testing.T) {
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := executor.ReadAdAudience(ended, &v1.ReadAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: "1", Name: audienceName})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, m.calls)
	})
}

// Over gRPC a caller that cancels waits for no answer, so the registry is called by itself. An error of the call is no
// word of Telegram about the account or the audience.
func TestACallThatIsCancelledIsAnError(t *testing.T) {
	const id = "2001"
	reading := func(ctx context.Context, executor adExecutor) error {
		_, err := executor.ReadAdAudience(ctx, &v1.ReadAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
		return err
	}
	deletion := func(ctx context.Context, executor adExecutor) error {
		_, err := executor.DeleteAdAudience(ctx, &v1.DeleteAdAudienceRequest{Account: account(accountID, credentials()), ExternalId: id, Name: audienceName})
		return err
	}
	checking := func(ctx context.Context, executor adExecutor) error {
		_, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: account(accountID, credentials())})
		return err
	}
	making := func(ctx context.Context, executor adExecutor) error {
		_, err := executor.ReplaceAdAudience(ctx, targetOf("", "Other"), listOf(crowd(1)...))
		return err
	}
	for name, tc := range map[string]struct {
		at    string
		ask   func(context.Context, adExecutor) error
		calls []string
	}{
		"a reading":              {readCall, reading, []string{readCall}},
		"a reading to delete":    {readCall, deletion, []string{readCall}},
		"a deletion":             {deleteCall, deletion, []string{readCall, deleteCall}},
		"the account of a check": {checkCall, checking, []string{checkCall}},
		"the list of a check":    {listCall, checking, []string{checkCall, listCall}},
		"a search by title":      {listCall, making, []string{listCall}},
		"a making":               {createCall, making, []string{listCall, createCall}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := newTelegram(t)
			m.add(audienceName)
			m.stall = func(call string) bool {
				if call == tc.at {
					cancel()
				}
				return call == tc.at
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(telegramads.New(&http.Client{Transport: m})))
			require.ErrorIs(t, tc.ask(ctx, registry), context.Canceled)
			assert.Equal(t, tc.calls, m.calls)
			assert.Len(t, m.audiences, 1)
		})
	}
}

func TestTheLongestAccountIDIsTaken(t *testing.T) {
	longest := strings.Repeat("a", 128)
	eachTelegram(t, func(t *testing.T, executor adExecutor, m *telegram) {
		m.refusals[checkCall] = ok(object{"account_id": longest})
		response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account("", credentials())})
		require.NoError(t, err)
		want := &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: longest}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}
