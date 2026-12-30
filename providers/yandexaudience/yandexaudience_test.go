package yandexaudience_test

import (
	"cmp"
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
	"github.com/getsphericon/integrations/providers/yandexaudience"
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
	failed     = v1.AdAudienceState_AD_AUDIENCE_STATE_FAILED
	missing    = v1.AdAudienceState_AD_AUDIENCE_STATE_MISSING

	secret = "example-secret"
	token  = "example-token"
)

type stored struct {
	name, status string
	// kind and owner are "uploading" and the login of the account when they are empty.
	kind, owner string
	rows        [][]string
}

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
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req,
		}, nil
	}
	call := req.Method + " " + req.URL.Path
	s.calls = append(s.calls, call)
	if refused, ok := s.refusals[call]; ok {
		if refused.status == 0 {
			return nil, errors.New("unreachable")
		}
		return answer(refused.status, refused.body)
	}
	switch base := req.URL.Scheme + "://" + req.URL.Host; {
	case base == "https://oauth.yandex.ru" && call == "POST /token":
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		s.forms = append(s.forms, req.PostForm)
		return answer(http.StatusOK, s.tokens)
	case req.Header.Get("Authorization") != "OAuth "+token:
		return answer(http.StatusUnauthorized, `{"errors":[{"error_type":"unauthorized"}],"code":401}`)
	case base == "https://login.yandex.ru" && call == "GET /info":
		return answer(http.StatusOK, fmt.Sprintf(`{"login":%q,"id":"1000034426","client_id":%q,"psuid":"1.A"}`, s.login, cmp.Or(s.app, "example-app")))
	case base == "https://api-audience.yandex.ru":
		return answer(s.manage(req))
	}
	return answer(http.StatusTeapot, "")
}

func (s *service) manage(req *http.Request) (int, string) {
	path := strings.TrimPrefix(req.URL.Path, "/v1/management/")
	if req.Method == http.MethodGet && path == "segments" {
		return http.StatusOK, s.list(req.URL.Query())
	}
	if req.Method == http.MethodPost && path == "segments/upload_csv_file" {
		s.made++
		s.segments[s.made] = &stored{name: "people.csv", status: "uploaded", rows: s.file(req)}
		return http.StatusOK, s.describe(s.made)
	}
	parts := strings.Split(path, "/")
	id, _ := strconv.Atoi(parts[1])
	segment := s.segments[id]
	if parts[0] != "segment" || segment == nil {
		return http.StatusNotFound, `{"errors":[{"error_type":"not_found"}],"code":404}`
	}
	switch {
	case req.Method == http.MethodDelete:
		delete(s.segments, id)
		return http.StatusOK, `{"success":true}`
	case parts[2] == "confirm":
		var body struct {
			Segment struct {
				Name        string
				Hashed      bool
				HashingAlg  string `json:"hashing_alg"`
				ContentType string `json:"content_type"`
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !body.Segment.Hashed ||
			body.Segment.HashingAlg != "SHA256" || body.Segment.ContentType != "unified" {
			s.t.Errorf("confirmed as %+v, %v", body, err)
		}
		segment.name, segment.status = body.Segment.Name, "is_processed"
		return http.StatusOK, s.describe(id)
	case parts[2] == "modify_data" && req.URL.Query().Get("modification_type") == "replace" && req.URL.Query().Get("check_size") == "false":
		rows := s.file(req)
		if slices.EqualFunc(rows, segment.rows, slices.Equal) {
			return http.StatusBadRequest, `{"errors":[{"error_type":"no_changes"}],"code":400}`
		}
		segment.rows, segment.status = rows, "is_updated"
		return http.StatusOK, s.describe(id)
	}
	return http.StatusBadRequest, `{"errors":[{"error_type":"invalid_parameter"}],"code":400}`
}

// file reads the one uploaded file and checks that its length was announced.
func (s *service) file(req *http.Request) [][]string {
	body, err := io.ReadAll(req.Body)
	if err != nil || int64(len(body)) != req.ContentLength {
		s.t.Errorf("sent %d bytes and announced %d, %v", len(body), req.ContentLength, err)
	}
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	file, _, err := req.FormFile("file")
	if err != nil {
		s.t.Errorf("no file: %v", err)
		return nil
	}
	rows, err := csv.NewReader(file).ReadAll()
	if err != nil || !slices.Equal(rows[0], []string{"email_SHA256", "phone_SHA256"}) {
		s.t.Errorf("file starts %v, %v", rows, err)
	}
	return rows[1:]
}

func (s *service) describe(id int) string {
	segment := s.segments[id]
	return fmt.Sprintf(`{"segment":{"type":%q,"id":%d,"name":%q,"status":%q,"owner":%q,"hashed":true}}`,
		cmp.Or(segment.kind, "uploading"), id, segment.name, segment.status, cmp.Or(segment.owner, "example-login"))
}

func (s *service) list(query url.Values) string {
	limit, _ := strconv.Atoi(query.Get("limit"))
	offset, _ := strconv.Atoi(query.Get("offset"))
	var items []string
	for i, id := range slices.Sorted(maps.Keys(s.segments)) {
		if i >= offset && len(items) < limit {
			items = append(items, strings.TrimSuffix(strings.TrimPrefix(s.describe(id), `{"segment":`), "}"))
		}
	}
	return `{"segments":[` + strings.Join(items, ",") + `]}`
}

func (s *service) refuse(call string, status int, kind string) {
	s.refusals[call] = refusal{status, fmt.Sprintf(`{"error":%q,"errors":[{"error_type":%q,"message":"person@example.com"}]}`, kind, kind)}
}

type adExecutor interface {
	integrations.AdAudienceExecutor
	integrations.OAuthExecutor
	integrations.ConnectionChecker
}

func each(t *testing.T, run func(t *testing.T, executor adExecutor, yandex *service)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			yandex := &service{
				t: t, login: "example-login", refusals: map[string]refusal{}, segments: map[int]*stored{},
				tokens: `{"token_type":"bearer","access_token":"example-token","expires_in":31536000,"refresh_token":"example-refresh"}`,
			}
			registry := executor.NewRegistry()
			if err := registry.Register(yandexaudience.New(&http.Client{Transport: yandex})); err != nil {
				t.Fatal(err)
			}
			if remote {
				run(t, integrationstest.Remote(t, registry).(adExecutor), yandex)
				return
			}
			run(t, registry, yandex)
		})
	}
}

func connection() *v1.OAuthConnection {
	return &v1.OAuthConnection{Account: "example-login", AccessToken: token}
}

func replace(t *testing.T, executor adExecutor, id string, members integrations.AdAudienceList) *v1.ReplaceAdAudienceResponse {
	t.Helper()
	response, err := executor.ReplaceAdAudience(t.Context(), &v1.AdAudienceTarget{
		ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, AccountId: "example-login",
		Oauth: connection(), ExternalId: id, Name: "Buyers 7KQ2",
	}, members)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func read(t *testing.T, executor adExecutor, id string) *v1.ReadAdAudienceResponse {
	t.Helper()
	response, err := executor.ReadAdAudience(t.Context(), &v1.ReadAdAudienceRequest{
		Name: "Buyers fixture", ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, AccountId: "example-login", Oauth: connection(), ExternalId: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func remove(t *testing.T, executor adExecutor, id string) v1.IssueKind {
	t.Helper()
	response, err := executor.DeleteAdAudience(t.Context(), &v1.DeleteAdAudienceRequest{
		Name: "Buyers fixture", ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, AccountId: "example-login", Oauth: connection(), ExternalId: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetIssue().GetKind()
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
		made := replace(t, executor, "", listOf(members...))
		if made.GetExternalId() != "1" || made.GetState() != processing || made.GetMembersSent() != 103 {
			t.Fatalf("made %v", made)
		}
		segment := yandex.segments[1]
		if segment.name != "Buyers 7KQ2" || len(segment.rows) != 103 {
			t.Fatalf("segment %q of %d rows", segment.name, len(segment.rows))
		}
		want := [][]string{
			{hashed("person@example.com"), hashed("79995551111")}, {"", hashed("15005550006")}, {hashed("person@xn--e1afmkfd.example"), ""},
		}
		if got := segment.rows[100:]; !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("rows %v, want %v", got, want)
		}
	})
}

func TestAReplacementTakesThePlaceOfTheList(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		id := replace(t, executor, "", listOf(crowd(120)...)).GetExternalId()
		if next := replace(t, executor, id, listOf(crowd(110)...)); next.GetExternalId() != id || next.GetState() != processing || next.GetMembersSent() != 110 {
			t.Fatalf("replaced %v", next)
		}
		if rows := yandex.segments[1].rows; len(rows) != 110 {
			t.Errorf("holds %d rows", len(rows))
		}
		// The same list again is no error, and the answer says what became of the segment.
		yandex.segments[1].status = "processed"
		if same := replace(t, executor, id, listOf(crowd(110)...)); same.GetState() != ready || same.GetIssue().GetKind() != unspecified || same.GetExternalId() != id {
			t.Errorf("the same list answers %v", same)
		}
		// Yandex takes a list that has grown short.
		if short := replace(t, executor, id, listOf(crowd(40)...)); short.GetExternalId() != id || len(yandex.segments[1].rows) != 40 {
			t.Errorf("a short list answers %v", short)
		}
		// A segment whose making was not answered is found by its name.
		if again := replace(t, executor, "", listOf(crowd(130)...)); again.GetExternalId() != id || len(yandex.segments) != 1 {
			t.Errorf("made again %v", again)
		}
	})
}

func TestNobodyStaysInASegmentTheListIsTooShortFor(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		if made := replace(t, executor, "", listOf(crowd(99)...)); made.GetState() != small || made.GetExternalId() != "" {
			t.Errorf("99 people make %v", made)
		}
		if slices.ContainsFunc(yandex.calls, func(call string) bool { return strings.HasPrefix(call, "POST") }) {
			t.Errorf("99 people were sent: %v", yandex.calls)
		}
		id := replace(t, executor, "", listOf(crowd(120)...)).GetExternalId()
		modify := "POST /v1/management/segment/" + id + "/modify_data"
		yandex.refuse(modify, http.StatusBadRequest, "invalid_uploading")
		// A refusal of a long list says nothing of its length.
		if long := replace(t, executor, id, listOf(crowd(100)...)); long.GetIssue().GetKind() != down || long.GetExternalId() != id || len(yandex.segments) != 1 {
			t.Errorf("a refused list of 100 answers %v", long)
		}
		if short := replace(t, executor, id, listOf(crowd(40)...)); short.GetState() != small || short.GetExternalId() != "" || len(yandex.segments) != 0 {
			t.Errorf("a refused list of 40 answers %v, %d segments stand", short, len(yandex.segments))
		}
		delete(yandex.refusals, modify)
		id = replace(t, executor, "", listOf(crowd(120)...)).GetExternalId()
		drop := "DELETE /v1/management/segment/" + id
		yandex.refuse(drop, http.StatusBadRequest, "invalid_parameter")
		if kept := replace(t, executor, id, listOf()); kept.GetIssue().GetKind() != setup || kept.GetExternalId() != id {
			t.Errorf("an empty list for a segment Yandex keeps answers %v", kept)
		}
		delete(yandex.refusals, drop)
		if empty := replace(t, executor, id, listOf()); empty.GetState() != small || len(yandex.segments) != 0 {
			t.Errorf("an empty list answers %v, %d segments stand", empty, len(yandex.segments))
		}
	})
}

func TestAnUploadThatIsNotConfirmedIsDeleted(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.refuse("POST /v1/management/segment/1/confirm", http.StatusServiceUnavailable, "backend_error")
		if made := replace(t, executor, "", listOf(crowd(100)...)); made.GetIssue().GetKind() != down || made.GetExternalId() != "" || len(yandex.segments) != 0 {
			t.Errorf("an unconfirmed upload answers %v, %d segments stand", made, len(yandex.segments))
		}
	})
}

func TestAnUploadThatCannotBeDeletedIsNoSuccess(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.refuse("POST /v1/management/segment/1/confirm", http.StatusTooManyRequests, "quota")
		yandex.refuse("DELETE /v1/management/segment/1", http.StatusTooManyRequests, "quota")
		if made := replace(t, executor, "", listOf(crowd(100)...)); made.GetIssue().GetKind() != throttled || made.GetExternalId() != "" {
			t.Errorf("answers %v", made)
		}
	})
}

func TestADeletionWhoseAnswerWasLostIsStillTooSmall(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, _ *service) {
		if again := replace(t, executor, "1", listOf(crowd(40)...)); again.GetState() != small || again.GetExternalId() != "" {
			t.Errorf("a short list for a deleted segment answers %v", again)
		}
	})
}

func TestASegmentOfSomeoneElseIsLeftAlone(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.segments[50] = &stored{name: "Buyers 7KQ2", status: "processed", kind: "lookalike"}
		yandex.segments[51] = &stored{name: "Buyers 7KQ2", status: "processed", owner: "another-login"}
		if empty := replace(t, executor, "", listOf()); empty.GetState() != small || len(yandex.segments) != 2 {
			t.Errorf("an empty list answers %v, %d segments stand", empty, len(yandex.segments))
		}
		if made := replace(t, executor, "", listOf(crowd(100)...)); made.GetExternalId() != "1" {
			t.Errorf("made %v", made)
		}
	})
}

func TestAnAnswerAboutNoSegmentIsNoSuccess(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		target := &v1.AdAudienceTarget{
			ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, AccountId: "example-login", Oauth: connection(), Name: "Buyers 7KQ2",
		}
		yandex.refusals["POST /v1/management/segment/1/confirm"] = refusal{http.StatusOK, `{}`}
		if made, err := executor.ReplaceAdAudience(t.Context(), target, listOf(crowd(100)...)); err == nil || len(yandex.segments) != 0 {
			t.Errorf("an empty confirmation answers %v, %d segments stand", made, len(yandex.segments))
		}
		target.ExternalId = "1"
		yandex.refusals["POST /v1/management/segment/1/modify_data"] = refusal{http.StatusOK, `{}`}
		if made, err := executor.ReplaceAdAudience(t.Context(), target, listOf(crowd(100)...)); err == nil {
			t.Errorf("an empty answer to a change is %v", made)
		}
	})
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
			yandex.segments[1150].status = status
			if got := read(t, executor, "1150"); got.GetState() != want {
				t.Errorf("%s reads %v", status, got)
			}
		}
		if got := read(t, executor, "4000"); got.GetState() != missing {
			t.Errorf("an unknown segment reads %v", got)
		}
	})
}

func TestASegmentDeletedAtYandexIsMissing(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		for _, id := range []string{"7", "../accounts"} {
			if got := replace(t, executor, id, listOf(crowd(100)...)); got.GetState() != missing || got.GetExternalId() != "" {
				t.Errorf("replacing %q answers %v", id, got)
			}
			if issue := remove(t, executor, id); issue != unspecified {
				t.Errorf("deleting %q answers %v", id, issue)
			}
		}
		if len(yandex.segments) != 0 {
			t.Error("made a segment in place of a deleted one")
		}
	})
}

func TestARefusalIsNamed(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		yandex.segments[1] = &stored{name: "Buyers 7KQ2", status: "processed"}
		for status, want := range map[int]v1.IssueKind{
			0: down, http.StatusUnauthorized: invalid, http.StatusForbidden: denied,
			http.StatusTooManyRequests: throttled, http.StatusServiceUnavailable: down,
		} {
			for call, issue := range map[string]func() v1.IssueKind{
				"GET /v1/management/segments":               func() v1.IssueKind { return read(t, executor, "1").GetIssue().GetKind() },
				"POST /v1/management/segment/1/modify_data": func() v1.IssueKind { return replace(t, executor, "1", listOf(crowd(100)...)).GetIssue().GetKind() },
				"DELETE /v1/management/segment/1":           func() v1.IssueKind { return remove(t, executor, "1") },
			} {
				yandex.refuse(call, status, "")
				if got := issue(); got != want {
					t.Errorf("%s answered %d is %v, want %v", call, status, got, want)
				}
				delete(yandex.refusals, call)
			}
		}
	})
}

func oauth(t *testing.T, executor adExecutor, account string, request *v1.OAuthRequest) *v1.OAuthResponse {
	t.Helper()
	request.ProviderId, request.SettingsVersion, request.Account = yandexaudience.ID, yandexaudience.SettingsVersion, account
	request.ClientId, request.ClientSecret = "example-app", secret
	response, err := executor.OAuth(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func exchange(state, query string) *v1.OAuthRequest {
	return &v1.OAuthRequest{Operation: &v1.OAuthRequest_Exchange{Exchange: &v1.OAuthExchange{
		State: state, CallbackQuery: query, CodeVerifier: "example-verifier", RedirectUri: "https://console.example.com/callback",
	}}}
}

func TestAnAuthorizationStartsAtYandex(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, _ *service) {
		response := oauth(t, executor, "example-login", &v1.OAuthRequest{Operation: &v1.OAuthRequest_Begin{Begin: &v1.OAuthBegin{
			State: "example-state", RedirectUri: "https://console.example.com/callback", CodeChallenge: "example-challenge",
		}}})
		want := "https://oauth.yandex.ru/authorize?" + url.Values{
			"response_type": {"code"}, "client_id": {"example-app"}, "redirect_uri": {"https://console.example.com/callback"}, "state": {"example-state"},
			"login_hint": {"example-login"}, "code_challenge": {"example-challenge"}, "code_challenge_method": {"S256"},
		}.Encode()
		if got := response.GetAuthorizationUrl(); got != want {
			t.Errorf("starts at %s, want %s", got, want)
		}
		verify := &v1.OAuthRequest{Operation: &v1.OAuthRequest_VerifyCallback{VerifyCallback: &v1.OAuthVerifyCallback{State: "s", CallbackQuery: "state=s&code=c"}}}
		if response := oauth(t, executor, "example-login", verify); response.GetIssue().GetKind() != unsupported || response.GetCallbackVerified() {
			t.Errorf("an unsigned callback verifies as %v", response)
		}
	})
}

func TestACodeBringsTokensOfTheNamedAccountOnly(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		for query, want := range map[string]v1.IssueKind{
			"code=c&state=s": unspecified, "code=c&state=other": invalid, "state=s": invalid, "code=c&code=d&state=s": invalid, "error=access_denied&state=s": invalid,
		} {
			response := oauth(t, executor, "example-login", exchange("s", query))
			if response.GetIssue().GetKind() != want || (response.GetTokens() != nil) != (want == unspecified) {
				t.Errorf("%s answers %v", query, response)
			}
		}
		if len(yandex.forms) != 1 || yandex.forms[0].Get("code") != "c" || yandex.forms[0].Get("code_verifier") != "example-verifier" ||
			yandex.forms[0].Get("client_secret") != secret || yandex.forms[0].Get("grant_type") != "authorization_code" {
			t.Errorf("asked for tokens with %v", yandex.forms)
		}
		if response := oauth(t, executor, "another-login", exchange("s", "code=c&state=s")); response.GetIssue().GetKind() != invalid || response.GetTokens() != nil {
			t.Errorf("another account's code answers %v", response)
		}
		yandex.app = "another-app"
		if response := oauth(t, executor, "example-login", exchange("s", "code=c&state=s")); response.GetIssue().GetKind() != invalid || response.GetTokens() != nil {
			t.Errorf("another app's token answers %v", response)
		}
		yandex.refuse("GET /info", http.StatusServiceUnavailable, "")
		if response := oauth(t, executor, "example-login", exchange("s", "code=c&state=s")); response.GetIssue().GetKind() != down || response.GetTokens() != nil {
			t.Errorf("a token of nobody known answers %v", response)
		}
	})
}

func TestATokenIsRefreshedLongBeforeItEnds(t *testing.T) {
	each(t, func(t *testing.T, executor adExecutor, yandex *service) {
		refresh := func() *v1.OAuthResponse {
			return oauth(t, executor, "example-login", &v1.OAuthRequest{Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "kept"}}})
		}
		const day = 24 * 3600
		for lifetime, want := range map[int64][2]int64{
			365 * day: {90 * day, 365 * day}, 10 * day: {5 * day, 10 * day}, 124234123534: {90 * day, 5 * 365 * day},
		} {
			yandex.tokens = fmt.Sprintf(`{"access_token":"example-token","refresh_token":"next","expires_in":%d}`, lifetime)
			tokens := refresh().GetTokens()
			if got := [2]int64{tokens.GetExpiresInSeconds(), tokens.GetRefreshExpiresInSeconds()}; got != want || tokens.GetRefreshToken() != "next" {
				t.Errorf("a token of %d seconds is told as %v, want %v", lifetime, got, want)
			}
		}
		for kind, want := range map[string]v1.IssueKind{"invalid_grant": invalid, "invalid_client": setup, "unauthorized_client": setup, "other": rejected} {
			yandex.refuse("POST /token", http.StatusBadRequest, kind)
			if got := refresh().GetIssue().GetKind(); got != want {
				t.Errorf("%s is %v, want %v", kind, got, want)
			}
		}
	})
}

func TestACheckNamesTheAccount(t *testing.T) {
	registry := executor.NewRegistry()
	yandex := &service{t: t, login: "example-login", refusals: map[string]refusal{}, segments: map[int]*stored{}}
	if err := registry.Register(yandexaudience.New(&http.Client{Transport: yandex})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, yandexaudience.ID, func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
		check := func(account, accountID string) *v1.CheckConnectionResponse {
			response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				ProviderId: yandexaudience.ID, SettingsVersion: version, AccountId: accountID,
				Oauth: &v1.OAuthConnection{Account: account, AccessToken: token},
			})
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		login := example.Account["login"]
		if got := check(login, login); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || got.GetAccountId() != login {
			t.Errorf("a working account answers %v", got)
		}
		for _, account := range [][2]string{{"another", ""}, {login, "another"}, {"", ""}} {
			if got := check(account[0], account[1]); got.GetIssue().GetKind() != invalid || got.GetAccess() != v1.CheckState_CHECK_STATE_UNAVAILABLE {
				t.Errorf("%v answers %v", account, got)
			}
		}
		yandex.refuse("GET /v1/management/segments", http.StatusForbidden, "access_denied")
		if got := check(login, ""); got.GetIssue().GetKind() != denied || got.GetAccess() != v1.CheckState_CHECK_STATE_UNAVAILABLE {
			t.Errorf("a token with no right to the audiences answers %v", got)
		}
		clear(yandex.refusals)
	})
}

func TestAnAnswerWithoutTheSegmentsSaysNothingOfOne(t *testing.T) {
	for name, test := range map[string]struct {
		body  string
		want  v1.IssueKind
		state v1.AdAudienceState
	}{
		"missing": {`{}`, down, v1.AdAudienceState_AD_AUDIENCE_STATE_UNSPECIFIED},
		"empty":   {`{"segments":[]}`, unspecified, missing},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, executor adExecutor, yandex *service) {
				yandex.refusals["GET /v1/management/segments"] = refusal{http.StatusOK, test.body}
				if got := read(t, executor, "1"); got.GetIssue().GetKind() != test.want || got.GetState() != test.state {
					t.Errorf("read = %v", got)
				}
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: yandexaudience.ID, SettingsVersion: yandexaudience.SettingsVersion, Oauth: connection(),
				})
				if err != nil || report.GetIssue().GetKind() != test.want {
					t.Errorf("check = %v, %v", report, err)
				}
			})
		})
	}
}
