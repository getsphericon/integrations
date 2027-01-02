package yandexaudience_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/yandexaudience"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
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
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	login       = "example-login"
	app         = "example-app"
	secret      = "example-secret"
	token       = "example-token"
	segmentName = "Buyers 7KQ2"
	redirect    = "https://console.example.com/callback"

	askToken = "POST /token"
	getOwner = "GET /info"
	getList  = "GET /v1/management/segments"
	upload   = "POST /v1/management/segments/upload_csv_file"
	// firstID is the ID of the first segment made, and the calls about it.
	firstID = "42"
	confirm = "POST /v1/management/segment/42/confirm"
	modify  = "POST /v1/management/segment/42/modify_data"
	drop    = "DELETE /v1/management/segment/42"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type stored struct {
	name, status string
	// kind and owner are "uploading" and the login of the account when they are empty.
	kind, owner string
	rows        [][]string
}

// refusal answers a call; a status of 0 is a lost connection.
type refusal struct {
	status int
	body   string
}

// service is Yandex: the OAuth server, whose token is it, and the segments of the account.
type service struct {
	t        *testing.T
	login    string
	app      string
	tokens   string
	refusals map[string]refusal
	segments map[int]*stored
	made     int
	forms    []url.Values
	calls    []string
	// before runs when a call comes in.
	before func(call string)
}

func newService(t *testing.T) *service {
	return &service{
		t: t, login: login, app: app, refusals: map[string]refusal{}, segments: map[int]*stored{}, made: 41,
		tokens: `{"token_type":"bearer","access_token":"example-token","expires_in":31536000,"refresh_token":"example-refresh"}`,
	}
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req,
		}, nil
	}
	call, authorized := req.Method+" "+req.URL.Path, req.Header.Get("Authorization") == "OAuth "+token
	expected := false
	switch req.URL.Scheme + "://" + req.URL.Host {
	case "https://oauth.yandex.ru":
		expected = call == askToken
	case "https://login.yandex.ru":
		expected = call == getOwner && authorized && req.URL.Query().Get("format") == "json"
	case "https://api-audience.yandex.ru":
		expected = strings.HasPrefix(req.URL.Path, "/v1/management/") && authorized
	}
	if !expected {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		assert.Fail(s.t, "an unexpected request", "%s %s", req.Method, req.URL)
		return answer(http.StatusTeapot, "")
	}
	s.calls = append(s.calls, call)
	if s.before != nil {
		s.before(call)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if refused, ok := s.refusals[call]; ok {
		if refused.status == 0 {
			return nil, errors.New("unreachable")
		}
		return answer(refused.status, refused.body)
	}
	switch call {
	case askToken:
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		s.forms = append(s.forms, req.PostForm)
		return answer(http.StatusOK, s.tokens)
	case getOwner:
		return answer(http.StatusOK, jsontest.Of(object{"login": s.login, "id": "1000034426", "client_id": s.app, "psuid": "1.A"}))
	}
	return answer(s.manage(req))
}

func (s *service) manage(req *http.Request) (int, string) {
	path := strings.TrimPrefix(req.URL.Path, "/v1/management/")
	if req.Method == http.MethodGet && path == "segments" {
		return http.StatusOK, s.list(req.URL.Query())
	}
	if req.Method == http.MethodPost && path == "segments/upload_csv_file" {
		s.made++
		s.segments[s.made] = &stored{name: "people.csv", status: "uploaded", rows: s.file(req)}
		return http.StatusOK, s.answer(s.made)
	}
	about, action, _ := strings.Cut(strings.TrimPrefix(path, "segment/"), "/")
	id, _ := strconv.Atoi(about)
	segment := s.segments[id]
	if !strings.HasPrefix(path, "segment/") || segment == nil {
		return http.StatusNotFound, `{"errors":[{"error_type":"not_found"}],"code":404}`
	}
	switch query := req.URL.Query(); {
	case req.Method == http.MethodDelete && action == "":
		delete(s.segments, id)
		return http.StatusOK, `{"success":true}`
	case req.Method == http.MethodPost && action == "confirm":
		type confirmed struct {
			ID          int
			Name        string
			Hashed      bool
			HashingAlg  string `json:"hashing_alg"`
			ContentType string `json:"content_type"`
		}
		var body struct{ Segment confirmed }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			assert.Fail(s.t, "an unreadable body", "%v", err)
		}
		assert.Equal(s.t, confirmed{ID: id, Name: body.Segment.Name, Hashed: true, HashingAlg: "SHA256", ContentType: "unified"}, body.Segment)
		segment.name, segment.status = body.Segment.Name, "is_processed"
		return http.StatusOK, s.answer(id)
	case req.Method == http.MethodPost && action == "modify_data" && query.Get("modification_type") == "replace" && query.Get("check_size") == "false":
		rows := s.file(req)
		if slices.EqualFunc(rows, segment.rows, slices.Equal) {
			return http.StatusBadRequest, `{"errors":[{"error_type":"no_changes"}],"code":400}`
		}
		segment.rows, segment.status = rows, "is_updated"
		return http.StatusOK, s.answer(id)
	}
	assert.Fail(s.t, "an unknown request", "%s %s", req.Method, req.URL)
	return http.StatusBadRequest, `{"errors":[{"error_type":"invalid_parameter"}],"code":400}`
}

// uploaded are the rows of the one file of a form, and how long its body was.
func uploaded(req *http.Request) (rows [][]string, length int64, err error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, 0, err
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	file, _, err := req.FormFile("file")
	if err != nil {
		return nil, int64(len(body)), err
	}
	rows, err = csv.NewReader(file).ReadAll()
	return rows, int64(len(body)), err
}

// file is the people of an upload. It checks that the length of the body was announced.
func (s *service) file(req *http.Request) [][]string {
	rows, length, err := uploaded(req)
	var header []string
	if len(rows) != 0 {
		header, rows = rows[0], rows[1:]
	}
	assert.Equal(s.t, req.ContentLength, length)
	assert.Equal(s.t, []string{"email_SHA256", "phone_SHA256"}, header)
	assert.NoError(s.t, err)
	return rows
}

func (s *service) describe(id int) object {
	segment := s.segments[id]
	return object{
		"type": cmp.Or(segment.kind, "uploading"), "id": id, "name": segment.name, "status": segment.status,
		"owner": cmp.Or(segment.owner, login), "hashed": true,
	}
}

func (s *service) answer(id int) string { return jsontest.Of(object{"segment": s.describe(id)}) }

func (s *service) list(query url.Values) string {
	limit, _ := strconv.Atoi(query.Get("limit"))
	offset, _ := strconv.Atoi(query.Get("offset"))
	assert.Positive(s.t, limit)
	items := []object{}
	for i, id := range slices.Sorted(maps.Keys(s.segments)) {
		if i >= offset && len(items) < limit {
			items = append(items, s.describe(id))
		}
	}
	return jsontest.Of(object{"segments": items})
}

func (s *service) refuse(call string, status int, kind string) {
	s.refusals[call] = refusal{status, jsontest.Of(object{
		"error": kind, "errors": list{object{"error_type": kind, "message": "person@example.com"}},
	})}
}

type adExecutor interface {
	integrations.AdAudienceExecutor
	integrations.OAuthExecutor
	integrations.ConnectionChecker
}

func each(t *testing.T, run func(t *testing.T, executor adExecutor, yandex *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			yandex := newService(t)
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(yandexaudience.New(&http.Client{Transport: yandex})))
			var called adExecutor = registry
			if mode == "grpc" {
				called = integrationstest.Remote(t, registry)
			}
			run(t, called, yandex)
		})
	}
}

// same asserts a whole answer.
func same(t *testing.T, want, got proto.Message) {
	t.Helper()
	assert.Empty(t, gocmp.Diff(want, got, protocmp.Transform()))
}

// issueOf is an issue of a kind, nil for none.
func issueOf(kind v1.IssueKind) *v1.Issue {
	if kind == unspecified {
		return nil
	}
	return &v1.Issue{Kind: kind}
}

func account(token string) *v1.Account {
	return &v1.Account{
		ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, Id: login,
		Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: token}},
	}
}

func targetOf(id string) *v1.AdAudienceTarget {
	return &v1.AdAudienceTarget{Account: account(token), ExternalId: id, Name: segmentName}
}

func replace(t *testing.T, executor adExecutor, id string, members ...*v1.AdAudienceMember) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), targetOf(id), listOf(members...))
	require.NoError(t, err)
	return response
}

// made makes a new segment, which gets this ID, of a list of count people.
func made(t *testing.T, executor adExecutor, id string, count int) {
	t.Helper()
	same(t, &v1.ReplaceAdAudienceResponse{ExternalId: id, State: processing, MembersSent: int64(count)}, replace(t, executor, "", crowd(count)...))
}

func read(t *testing.T, executor adExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{Name: segmentName, Account: account(token), ExternalId: id})
	require.NoError(t, err)
	return response
}

func remove(t *testing.T, executor adExecutor, id string) *v1.DeleteAdAudienceResponse {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{Name: segmentName, Account: account(token), ExternalId: id})
	require.NoError(t, err)
	return response
}

func listOf(members ...*v1.AdAudienceMember) integrations.AdAudienceList {
	return func(yield func(*v1.AdAudienceMember, error) bool) {
		for _, member := range members {
			if !yield(member, nil) {
				return
			}
		}
	}
}

func crowd(count int) []*v1.AdAudienceMember {
	members := make([]*v1.AdAudienceMember, count)
	for i := range members {
		members[i] = &v1.AdAudienceMember{Email: fmt.Sprintf("person-%d@example.com", i)}
	}
	return members
}

// rowsOf are the rows of a crowd.
func rowsOf(count int) [][]string {
	var rows [][]string
	for _, member := range crowd(count) {
		rows = append(rows, []string{hashed(member.GetEmail()), ""})
	}
	return rows
}

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestAListBecomesASegmentOfHashes(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		members := append(crowd(100),
			&v1.AdAudienceMember{Email: " Person@Example.COM ", Phone: "+79995551111"},
			&v1.AdAudienceMember{Email: "анна@example.com", Phone: "+15005550006"},
			&v1.AdAudienceMember{Email: "person@пример.example", Phone: "8 999 555-11-11"},
			// Neither can be written the way Yandex does.
			&v1.AdAudienceMember{Email: "no address", Phone: "12"},
			&v1.AdAudienceMember{},
		)
		same(t, &v1.ReplaceAdAudienceResponse{ExternalId: firstID, State: processing, MembersSent: 103}, replace(t, executor, "", members...))
		require.Contains(t, yandex.segments, 42)
		assert.Equal(t, segmentName, yandex.segments[42].name)
		want := append(rowsOf(100),
			[]string{hashed("person@example.com"), hashed("79995551111")}, []string{"", hashed("15005550006")}, []string{hashed("person@xn--e1afmkfd.example"), ""})
		assert.Equal(t, want, yandex.segments[42].rows)
		assert.Equal(t, []string{getList, upload, confirm}, yandex.calls)
	})
}

func TestAReplacementTakesThePlaceOfTheList(t *testing.T) {
	answer := func(state v1.AdAudienceState, count int64) *v1.ReplaceAdAudienceResponse {
		return &v1.ReplaceAdAudienceResponse{ExternalId: firstID, State: state, MembersSent: count}
	}
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		made(t, executor, firstID, 120)
		same(t, answer(processing, 110), replace(t, executor, firstID, crowd(110)...))
		assert.Equal(t, rowsOf(110), yandex.segments[42].rows)
		// The same list again is no error, and the answer says what became of the segment.
		yandex.segments[42].status = "processed"
		same(t, answer(ready, 110), replace(t, executor, firstID, crowd(110)...))
		// Yandex takes a list that has grown short.
		same(t, answer(processing, 40), replace(t, executor, firstID, crowd(40)...))
		assert.Equal(t, rowsOf(40), yandex.segments[42].rows)
		// A segment whose making was not answered is found by its name.
		same(t, answer(processing, 130), replace(t, executor, "", crowd(130)...))
		assert.Equal(t, rowsOf(130), yandex.segments[42].rows)
		assert.Len(t, yandex.segments, 1)
	})
}

func TestNobodyStaysInASegmentTheListIsTooShortFor(t *testing.T) {
	tooSmall := &v1.ReplaceAdAudienceResponse{State: small}
	t.Run("a new one", func(t *testing.T) {
		each(t, func(t *testing.T, executor adExecutor, yandex *service) {
			same(t, tooSmall, replace(t, executor, "", crowd(99)...))
			// The people were not sent.
			assert.Equal(t, []string{getList}, yandex.calls)
		})
	})
	t.Run("a refusal of the account", func(t *testing.T) {
		each(t, func(t *testing.T, executor adExecutor, yandex *service) {
			made(t, executor, firstID, 120)
			yandex.refuse(modify, http.StatusTooManyRequests, "quota")
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: firstID, Issue: issueOf(throttled)}, replace(t, executor, firstID, crowd(40)...))
			assert.Len(t, yandex.segments, 1)
		})
	})
	t.Run("a list Yandex refuses", func(t *testing.T) {
		each(t, func(t *testing.T, executor adExecutor, yandex *service) {
			made(t, executor, firstID, 120)
			yandex.refuse(modify, http.StatusBadRequest, "invalid_uploading")
			// A refusal of a long list says nothing of its length.
			same(t, &v1.ReplaceAdAudienceResponse{ExternalId: firstID, Issue: issueOf(down)}, replace(t, executor, firstID, crowd(100)...))
			assert.Len(t, yandex.segments, 1)
			same(t, tooSmall, replace(t, executor, firstID, crowd(99)...))
			assert.Empty(t, yandex.segments)
		})
	})
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict} {
		t.Run("an empty list for a segment Yandex keeps: "+strconv.Itoa(status), func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				made(t, executor, firstID, 120)
				yandex.refuse(drop, status, "invalid_parameter")
				same(t, &v1.ReplaceAdAudienceResponse{ExternalId: firstID, Issue: issueOf(setup)}, replace(t, executor, firstID))
				delete(yandex.refusals, drop)
				same(t, tooSmall, replace(t, executor, firstID))
				assert.Empty(t, yandex.segments)
			})
		})
	}
}

func TestAnUploadThatIsNotConfirmedIsDeleted(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.refuse(confirm, http.StatusServiceUnavailable, "backend_error")
		same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(down)}, replace(t, executor, "", crowd(100)...))
		assert.Empty(t, yandex.segments)
		assert.Equal(t, []string{getList, upload, confirm, drop}, yandex.calls)
	})
}

func TestAnUploadThatCannotBeDeletedIsNoSuccess(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.refuse(confirm, http.StatusTooManyRequests, "quota")
		// Its issue is not the one of the upload.
		yandex.refuse(drop, http.StatusForbidden, "access_denied")
		same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(throttled)}, replace(t, executor, "", crowd(100)...))
		assert.Equal(t, []string{getList, upload, confirm, drop}, yandex.calls)
	})
}

func TestADeletionWhoseAnswerWasLostIsStillTooSmall(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		same(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, firstID, crowd(40)...))
		assert.Equal(t, []string{modify}, yandex.calls)
	})
}

func TestASegmentOfSomeoneElseIsLeftAlone(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.segments[50] = &stored{name: segmentName, status: "processed", kind: "lookalike"}
		yandex.segments[51] = &stored{name: segmentName, status: "processed", owner: "another-login"}
		yandex.segments[52] = &stored{name: "Other", status: "processed"}
		same(t, &v1.ReplaceAdAudienceResponse{State: small}, replace(t, executor, ""))
		assert.Len(t, yandex.segments, 3)
		made(t, executor, firstID, 100)
		for id := 50; id <= 52; id++ {
			assert.Empty(t, yandex.segments[id].rows)
		}
	})
}

func TestAnAnswerAboutNoSegmentIsNoSuccess(t *testing.T) {
	for name, tc := range map[string]struct {
		call, external string
		segment        object
		calls          []string
	}{
		"an empty upload":             {upload, "", object{}, []string{getList, upload}},
		"an empty confirmation":       {confirm, "", object{}, []string{getList, upload, confirm, drop}},
		"a confirmation of another":   {confirm, "", object{"segment": object{"id": 2}}, []string{getList, upload, confirm, drop}},
		"an empty answer to a change": {modify, firstID, object{}, []string{modify}},
		"a change of another":         {modify, firstID, object{"segment": object{"id": 2}}, []string{modify}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.refusals[tc.call] = refusal{http.StatusOK, jsontest.Of(tc.segment)}
				_, err := executor.ReplaceAdAudience(t.Context(), targetOf(tc.external), listOf(crowd(100)...))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, tc.calls, yandex.calls)
				assert.Empty(t, yandex.segments)
			})
		})
	}
}

func TestAListThatBreaksOffChangesNothing(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		broken := errors.New("the list broke off")
		_, err := executor.ReplaceAdAudience(t.Context(), targetOf(firstID), func(yield func(*v1.AdAudienceMember, error) bool) {
			for _, member := range crowd(100) {
				if !yield(member, nil) {
					return
				}
			}
			yield(nil, broken)
		})
		require.ErrorIs(t, err, broken)
		assert.Empty(t, yandex.calls)
	})
}

// Over gRPC a caller that cancels waits for no answer, so the registry is called by itself. An error of the call is no
// word of Yandex about the account or the segment.
func TestACallThatIsCancelledIsAnError(t *testing.T) {
	replacing := func(id string, count int) func(context.Context, adExecutor) error {
		return func(ctx context.Context, executor adExecutor) error {
			_, err := executor.ReplaceAdAudience(ctx, targetOf(id), listOf(crowd(count)...))
			return err
		}
	}
	exchanging := func(ctx context.Context, executor adExecutor) error {
		request := exchange("s", "code=c&state=s")
		request.Account = client(login, app, secret)
		_, err := executor.OAuth(ctx, request)
		return err
	}
	checking := func(ctx context.Context, executor adExecutor) error {
		_, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: account(token)})
		return err
	}
	for name, tc := range map[string]struct {
		at    string
		ask   func(context.Context, adExecutor) error
		calls []string
	}{
		"a search by name":  {getList, replacing("", 100), []string{getList}},
		"an upload":         {upload, replacing("", 100), []string{getList, upload}},
		"a confirmation":    {confirm, replacing("", 100), []string{getList, upload, confirm, drop}},
		"a change":          {modify, replacing(firstID, 100), []string{modify}},
		"an emptied list":   {drop, replacing(firstID, 0), []string{drop}},
		"an exchange":       {askToken, exchanging, []string{askToken}},
		"the owner's login": {getOwner, exchanging, []string{askToken, getOwner}},
		"a reading": {getList, func(ctx context.Context, executor adExecutor) error {
			_, err := executor.ReadAdAudience(ctx, &v1.ReadAdAudienceRequest{Name: segmentName, Account: account(token), ExternalId: firstID})
			return err
		}, []string{getList}},
		"a deletion": {drop, func(ctx context.Context, executor adExecutor) error {
			_, err := executor.DeleteAdAudience(ctx, &v1.DeleteAdAudienceRequest{Name: segmentName, Account: account(token), ExternalId: firstID})
			return err
		}, []string{drop}},
		"the owner of a check":   {getOwner, checking, []string{getOwner}},
		"the audiences, a check": {getList, checking, []string{getOwner, getList}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			yandex := newService(t)
			yandex.before = func(call string) {
				if call == tc.at {
					cancel()
				}
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(yandexaudience.New(&http.Client{Transport: yandex})))
			require.ErrorIs(t, tc.ask(ctx, registry), context.Canceled)
			assert.Equal(t, tc.calls, yandex.calls)
			// An upload that became no segment is deleted all the same.
			assert.Empty(t, yandex.segments)
		})
	}
}

func TestTheStateOfASegment(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		// The one asked for is on the second page.
		for id := range 1200 {
			yandex.segments[id+1] = &stored{name: "Other", status: "processed"}
		}
		for status, want := range map[string]v1.AdAudienceState{
			"uploaded": processing, "is_processed": processing, "is_updated": processing,
			"processed": ready, "few_data": small, "processing_failed": failed,
		} {
			t.Run(status, func(t *testing.T) {
				yandex.segments[1150].status = status
				same(t, &v1.ReadAdAudienceResponse{State: want}, read(t, executor, "1150"))
			})
		}
		t.Run("an unknown segment", func(t *testing.T) {
			same(t, &v1.ReadAdAudienceResponse{State: missing}, read(t, executor, "4000"))
		})
	})
}

func TestASegmentDeletedAtYandexIsMissing(t *testing.T) {
	for id, calls := range map[string][]string{
		firstID: {modify, drop},
		// What is no ID makes no address.
		"../accounts": nil,
	} {
		t.Run(id, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				same(t, &v1.ReplaceAdAudienceResponse{State: missing}, replace(t, executor, id, crowd(100)...))
				same(t, &v1.DeleteAdAudienceResponse{}, remove(t, executor, id))
				assert.Equal(t, calls, yandex.calls)
				assert.Empty(t, yandex.segments)
			})
		})
	}
}

func TestASegmentIsDeleted(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		made(t, executor, firstID, 100)
		yandex.refuse(drop, http.StatusBadRequest, "invalid_parameter")
		same(t, &v1.DeleteAdAudienceResponse{Issue: issueOf(setup)}, remove(t, executor, firstID))
		assert.Len(t, yandex.segments, 1)
		clear(yandex.refusals)
		same(t, &v1.DeleteAdAudienceResponse{}, remove(t, executor, firstID))
		assert.Empty(t, yandex.segments)
	})
}

func TestARefusalIsNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		want   v1.IssueKind
	}{
		"no answer": {0, down}, "401": {http.StatusUnauthorized, invalid}, "403": {http.StatusForbidden, denied},
		"429": {http.StatusTooManyRequests, throttled}, "503": {http.StatusServiceUnavailable, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.segments[42] = &stored{name: segmentName, status: "processed"}
				for _, call := range []string{getList, modify, drop, upload} {
					yandex.refuse(call, tc.status, "")
				}
				issue := issueOf(tc.want)
				same(t, &v1.ReadAdAudienceResponse{Issue: issue}, read(t, executor, firstID))
				same(t, &v1.ReplaceAdAudienceResponse{ExternalId: firstID, Issue: issue}, replace(t, executor, firstID, crowd(100)...))
				same(t, &v1.ReplaceAdAudienceResponse{Issue: issue}, replace(t, executor, "", crowd(100)...))
				same(t, &v1.DeleteAdAudienceResponse{Issue: issue}, remove(t, executor, firstID))
				clear(yandex.segments)
				delete(yandex.refusals, getList)
				same(t, &v1.ReplaceAdAudienceResponse{Issue: issue}, replace(t, executor, "", crowd(100)...))
				assert.Equal(t, []string{getList, modify, getList, drop, getList, upload}, yandex.calls)
			})
		})
	}
}

// client is the account as it authorizes, by the app at Yandex.
func client(login, id, secret string) *v1.Account {
	return &v1.Account{
		ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, Id: login,
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: id, ClientSecret: secret}},
	}
}

func oauth(t *testing.T, executor adExecutor, account *v1.Account, request *v1.OAuthRequest) *v1.OAuthResponse {
	t.Helper()
	asked := proto.CloneOf(request)
	asked.Account = account
	response, err := executor.OAuth(t.Context(), asked)
	require.NoError(t, err)
	return response
}

func beginning(state, redirect, challenge string) *v1.OAuthRequest {
	return &v1.OAuthRequest{Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{State: state, RedirectUri: redirect, CodeChallenge: challenge}}}
}

func exchange(state, query string) *v1.OAuthRequest {
	return &v1.OAuthRequest{Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{
		State: state, CallbackQuery: query, CodeVerifier: "example-verifier", RedirectUri: redirect,
	}}}
}

func refreshing() *v1.OAuthRequest {
	return &v1.OAuthRequest{Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "kept"}}}
}

func TestAnAuthorizationStartsAtYandex(t *testing.T) {
	query := url.Values{
		"response_type": {"code"}, "client_id": {app}, "redirect_uri": {redirect}, "state": {"example-state"}, "login_hint": {login},
	}
	challenged := maps.Clone(query)
	challenged["code_challenge"], challenged["code_challenge_method"] = []string{"example-challenge"}, []string{"S256"}
	for name, tc := range map[string]struct {
		app     string
		request *v1.OAuthRequest
		want    url.Values
	}{
		"with a challenge":    {app, beginning("example-state", redirect, "example-challenge"), challenged},
		"without a challenge": {app, beginning("example-state", redirect, ""), query},
		"no app":              {"", beginning("example-state", redirect, "example-challenge"), nil},
		"no state":            {app, beginning("", redirect, "example-challenge"), nil},
		"no address to come back to": {
			app, beginning("example-state", "", "example-challenge"), nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				want := &v1.OAuthResponse{Issue: issueOf(setup)}
				if tc.want != nil {
					want = &v1.OAuthResponse{AuthorizationUrl: "https://oauth.yandex.ru/authorize?" + tc.want.Encode()}
				}
				same(t, want, oauth(t, executor, client(login, tc.app, secret), tc.request))
				assert.Empty(t, yandex.calls)
			})
		})
	}
}

// Yandex signs no callback, so there is no secret to check one by: it is never said to be verified.
func TestAnUnsignedCallbackIsNotVerified(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		verify := &v1.OAuthRequest{Operation: &v1.OAuthRequest_VerifyCallback{VerifyCallback: &v1.OAuthVerifyCallback{State: "s", CallbackQuery: "state=s&code=c"}}}
		same(t, &v1.OAuthResponse{Issue: issueOf(unsupported)}, oauth(t, executor, client(login, app, secret), verify))
		assert.Empty(t, yandex.calls)
	})
}

func TestACodeBringsTokensOfTheNamedAccountOnly(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		const year = 365 * 24 * 3600
		want := &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
			AccessToken: token, RefreshToken: "example-refresh", ExpiresInSeconds: 90 * 24 * 3600, RefreshExpiresInSeconds: year,
		}}
		same(t, want, oauth(t, executor, client(login, app, secret), exchange("s", "code=c&state=s")))
		assert.Equal(t, []url.Values{{
			"grant_type": {"authorization_code"}, "code": {"c"}, "code_verifier": {"example-verifier"}, "client_id": {app}, "client_secret": {secret},
		}}, yandex.forms)
		assert.Equal(t, []string{askToken, getOwner}, yandex.calls)
		// An authorization that began without a challenge has no verifier.
		unproven := exchange("s", "code=c&state=s")
		unproven.GetExchange().CodeVerifier = ""
		same(t, want, oauth(t, executor, client(login, app, secret), unproven))
		require.Len(t, yandex.forms, 2)
		assert.Equal(t, url.Values{"grant_type": {"authorization_code"}, "code": {"c"}, "client_id": {app}, "client_secret": {secret}}, yandex.forms[1])
	})
	for name, tc := range map[string]struct {
		account *v1.Account
		change  func(yandex *service)
		want    v1.IssueKind
	}{
		"another account's code": {client("another-login", app, secret), func(*service) {}, invalid},
		"another app's token":    {client(login, app, secret), func(yandex *service) { yandex.app = "another-app" }, invalid},
		"a token of nobody known": {
			client(login, app, secret), func(yandex *service) { yandex.refuse(getOwner, http.StatusServiceUnavailable, "") }, down,
		},
		"a token of no login": {client(login, app, secret), func(yandex *service) { yandex.login = "" }, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				tc.change(yandex)
				same(t, &v1.OAuthResponse{Issue: issueOf(tc.want)}, oauth(t, executor, tc.account, exchange("s", "code=c&state=s")))
				assert.Equal(t, []string{askToken, getOwner}, yandex.calls)
			})
		})
	}
}

func TestACallbackThatIsNotOfTheAuthorizationBringsNoToken(t *testing.T) {
	for name, tc := range map[string]struct{ state, query string }{
		"another state":  {"s", "code=c&state=other"},
		"no state":       {"s", "code=c"},
		"no code":        {"s", "state=s"},
		"an empty code":  {"s", "code=&state=s"},
		"two codes":      {"s", "code=c&code=d&state=s"},
		"access refused": {"s", "error=access_denied&state=s"},
		"malformed":      {"s", "code=c&state=s&more=%zz"},
		// Anyone can send back an empty state.
		"an authorization without a state": {"", "code=c&state="},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				same(t, &v1.OAuthResponse{Issue: issueOf(invalid)}, oauth(t, executor, client(login, app, secret), exchange(tc.state, tc.query)))
				assert.Empty(t, yandex.calls)
			})
		})
	}
}

func TestAnAppWithoutItsKeysAsksForNoToken(t *testing.T) {
	for name, account := range map[string]*v1.Account{"no client ID": client(login, "", secret), "no secret": client(login, app, "")} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				for _, request := range []*v1.OAuthRequest{exchange("s", "code=c&state=s"), refreshing()} {
					same(t, &v1.OAuthResponse{Issue: issueOf(setup)}, oauth(t, executor, account, request))
				}
				assert.Empty(t, yandex.calls)
			})
		})
	}
}

func TestATokenIsRefreshedLongBeforeItEnds(t *testing.T) {
	const day = 24 * 3600
	for name, tc := range map[string]struct {
		lifetime, want, refresh int64
	}{
		"a year":             {365 * day, 90 * day, 365 * day},
		"ten days":           {10 * day, 5 * day, 10 * day},
		"a second":           {1, 1, 1},
		"thousands of years": {124234123534, 90 * day, 5 * 365 * day},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.tokens = jsontest.Of(object{"access_token": token, "refresh_token": "next", "expires_in": tc.lifetime, "scope": "audience:read audience:write"})
				want := &v1.OAuthResponse{Tokens: &v1.OAuthTokens{
					AccessToken: token, RefreshToken: "next", ExpiresInSeconds: tc.want, RefreshExpiresInSeconds: tc.refresh,
					GrantedScopes: []string{"audience:read", "audience:write"},
				}}
				same(t, want, oauth(t, executor, client(login, app, secret), refreshing()))
				assert.Equal(t, []url.Values{{"grant_type": {"refresh_token"}, "refresh_token": {"kept"}, "client_id": {app}, "client_secret": {secret}}}, yandex.forms)
				assert.Equal(t, []string{askToken}, yandex.calls)
			})
		})
	}
}

func TestARefusedRefreshIsNamed(t *testing.T) {
	for kind, want := range map[string]v1.IssueKind{
		"invalid_grant": invalid, "bad_verification_code": invalid,
		"invalid_client": setup, "unauthorized_client": setup, "invalid_scope": setup, "other": rejected,
	} {
		t.Run(kind, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				// The OAuth server names the error alone.
				yandex.refusals[askToken] = refusal{http.StatusBadRequest, jsontest.Of(object{"error": kind, "error_description": "person@example.com"})}
				same(t, &v1.OAuthResponse{Issue: issueOf(want)}, oauth(t, executor, client(login, app, secret), refreshing()))
			})
		})
	}
}

func TestAMalformedTokenAnswerIsNoToken(t *testing.T) {
	for name, body := range map[string]string{
		"no access token":     `{"refresh_token":"next","expires_in":86400}`,
		"no refresh token":    `{"access_token":"example-token","expires_in":86400}`,
		"no lifetime":         `{"access_token":"example-token","refresh_token":"next"}`,
		"a negative lifetime": `{"access_token":"example-token","refresh_token":"next","expires_in":-1}`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.tokens = body
				request := refreshing()
				request.Account = client(login, app, secret)
				_, err := executor.OAuth(t.Context(), request)
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{askToken}, yandex.calls)
			})
		})
	}
}

func TestACheckNamesTheAccount(t *testing.T) {
	const available, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE
	registry := executor.NewRegistry()
	yandex := newService(t)
	require.NoError(t, registry.Register(yandexaudience.New(&http.Client{Transport: yandex})))
	integrationstest.SettingsVersions(t, registry, yandexaudience.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		saved := example.Account["login"]
		for name, tc := range map[string]struct {
			login, token, refuse string
			status               int
			want                 *v1.CheckConnectionResponse
			calls                []string
		}{
			"a working account": {saved, token, "", 0, &v1.CheckConnectionResponse{Access: available, AccountId: saved}, []string{getOwner, getList}},
			"the token of another login": {
				"another", token, "", 0, &v1.CheckConnectionResponse{Access: refused, Issue: issueOf(invalid)}, []string{getOwner},
			},
			"no right to the audiences": {
				saved, token, getList, http.StatusForbidden, &v1.CheckConnectionResponse{Access: refused, Issue: issueOf(denied)}, []string{getOwner, getList},
			},
			"an ended token": {
				saved, token, getOwner, http.StatusUnauthorized, &v1.CheckConnectionResponse{Access: refused, Issue: issueOf(invalid)}, []string{getOwner},
			},
			"an owner nobody tells": {
				saved, token, getOwner, http.StatusServiceUnavailable,
				&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issueOf(down)}, []string{getOwner},
			},
			"throttled": {
				saved, token, getList, http.StatusTooManyRequests,
				&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issueOf(throttled)}, []string{getOwner, getList},
			},
			"no token": {saved, "", "", 0, &v1.CheckConnectionResponse{Access: refused, Issue: issueOf(invalid)}, nil},
		} {
			t.Run(name, func(t *testing.T) {
				clear(yandex.refusals)
				yandex.calls = nil
				if tc.refuse != "" {
					yandex.refuse(tc.refuse, tc.status, "access_denied")
				}
				asked := account(tc.token)
				asked.SettingsVersion, asked.Id = version, tc.login
				response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: asked})
				require.NoError(t, err)
				same(t, tc.want, response)
				assert.Equal(t, tc.calls, yandex.calls)
			})
		}
	})
}

func TestAnAnswerWithoutTheSegmentsSaysNothingOfOne(t *testing.T) {
	for name, test := range map[string]struct {
		body  string
		want  v1.IssueKind
		state v1.AdAudienceState
	}{
		"missing": {`{}`, down, unstated},
		"null":    {`{"segments":null}`, down, unstated},
		"empty":   {`{"segments":[]}`, unspecified, missing},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.refusals[getList] = refusal{http.StatusOK, test.body}
				same(t, &v1.ReadAdAudienceResponse{State: test.state, Issue: issueOf(test.want)}, read(t, executor, firstID))
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(token)})
				require.NoError(t, err)
				assert.Equal(t, test.want, report.GetIssue().GetKind())
				if test.want != unspecified {
					// No segment is made beside one that may stand.
					same(t, &v1.ReplaceAdAudienceResponse{Issue: issueOf(test.want)}, replace(t, executor, "", crowd(100)...))
					assert.Empty(t, yandex.segments)
				}
			})
		})
	}
}
