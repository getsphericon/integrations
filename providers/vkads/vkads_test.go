package vkads_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/vkads"
)

const (
	unspecified = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
	invalid     = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied      = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup       = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
	down        = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	rejected    = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
)

// service is VK Ads: it answers the token requests with one reply and lists the leads as documented.
type service struct {
	status  int
	body    string
	failure error
	leads   []map[string]any
	forms   []url.Values
	queries []url.Values
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example.com/"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req,
		}, nil
	}
	if s.failure != nil {
		return nil, s.failure
	}
	if req.URL.Scheme != "https" || req.URL.Host != "ads.vk.ru" {
		return answer(http.StatusTeapot, "")
	}
	if req.Method == http.MethodPost && req.URL.Path == "/api/v2/oauth2/token.json" {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		s.forms = append(s.forms, req.PostForm)
		return answer(s.status, s.body)
	}
	if req.Method != http.MethodGet || req.URL.Path != "/api/v1/lead_ads/leads.json" || req.Header.Get("Authorization") != "Bearer example-token" {
		return answer(http.StatusUnauthorized, `{"code":"invalid_token","message":"Unknown access token"}`)
	}
	s.queries = append(s.queries, req.URL.Query())
	if s.status != 0 {
		return answer(s.status, s.body)
	}
	return answer(http.StatusOK, s.list(req.URL.Query()))
}

func (s *service) list(query url.Values) string {
	limit, _ := strconv.Atoi(query.Get("limit"))
	offset, _ := strconv.Atoi(query.Get("offset"))
	created := func(l map[string]any) string { return l["created_at"].(string) }
	found := slices.DeleteFunc(append([]map[string]any{}, s.leads...), func(l map[string]any) bool {
		until := query.Get("_created_at__lte")
		return created(l) < query.Get("_created_at__gte") || until != "" && created(l) > until
	})
	slices.SortStableFunc(found, func(a, b map[string]any) int { return strings.Compare(created(a), created(b)) })
	total := len(found)
	found = found[min(offset, total):min(offset+limit, total)]
	body, _ := json.Marshal(map[string]any{"count": total, "offset": offset, "limit": limit, "items": found})
	return string(body)
}

func each(t *testing.T, setup func() *service, run func(t *testing.T, executor integrations.Executor, vk *service)) {
	t.Helper()
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded", true: "grpc"}[remote], func(t *testing.T) {
			vk := setup()
			registry := executor.NewRegistry()
			if err := registry.Register(vkads.New(&http.Client{Transport: vk})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if remote {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, vk)
		})
	}
}

func oauth(token string) *v1.OAuthConnection {
	return &v1.OAuthConnection{Account: "example-client", AccessToken: token}
}

func lead(id int, created string, contact map[string]any) map[string]any {
	return map[string]any{"id": strconv.Itoa(id), "created_at": created, "contact_info": contact}
}

func person(email string) map[string]any { return map[string]any{"email": email} }

func pageOf(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	reply, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: "example-client", Oauth: oauth("example-token"),
		StreamId: "leads", SyncMode: "backfill", Window: window, Checkpoint: checkpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// tracked are the message ids of the events of the operations.
func tracked(operations []*v1.ImportOperation) []string {
	var ids []string
	for _, operation := range operations {
		if operation.GetEvent().GetTrack() != nil {
			ids = append(ids, operation.GetEvent().GetMessageId())
		}
	}
	return ids
}

func TestTheKeysBringATokenAndARefreshReplacesIt(t *testing.T) {
	tokens := `{"access_token":"new-token","token_type":"bearer","scope":"read_ads,read_payments","expires_in":%s,"refresh_token":%q}`
	issue := &v1.OAuthRequest{Operation: &v1.OAuthRequest_ClientCredentials{ClientCredentials: &v1.OAuthClientCredentials{}}}
	refresh := &v1.OAuthRequest{Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "kept-refresh"}}}
	for name, tc := range map[string]struct {
		request *v1.OAuthRequest
		status  int
		body    string
		want    v1.IssueKind
		grant   string
		refresh string
	}{
		"issued, with a lifetime in quotes":     {issue, 200, fmt.Sprintf(tokens, `"86400"`, "new-refresh"), unspecified, "client_credentials", "new-refresh"},
		"refreshed":                             {refresh, 200, fmt.Sprintf(tokens, "86400", "new-refresh"), unspecified, "refresh_token", "new-refresh"},
		"refreshed with the same refresh token": {refresh, 200, fmt.Sprintf(tokens, "86400", ""), unspecified, "refresh_token", "kept-refresh"},
		"at the limit of tokens":                {issue, 403, "", setup, "client_credentials", ""},
		"wrong keys":                            {issue, 401, `{"code":"invalid_client","message":"Invalid client id or secret provided"}`, invalid, "client_credentials", ""},
		"a refresh token that ended":            {refresh, 401, `{"code":"invalid_token","message":"Unknown access token"}`, invalid, "refresh_token", ""},
		"a refresh that is forbidden":           {refresh, 403, "", denied, "refresh_token", ""},
		"a refresh that is malformed":           {refresh, 400, "", invalid, "refresh_token", ""},
		"throttled":                             {issue, 429, "", throttled, "client_credentials", ""},
		"an address that is not there":          {refresh, 404, "", rejected, "refresh_token", ""},
		"down":                                  {refresh, 502, "<html>", down, "refresh_token", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{status: tc.status, body: tc.body} }, func(t *testing.T, executor integrations.Executor, vk *service) {
				t.Helper()
				request := &v1.OAuthRequest{
					ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, Account: "example-client", ClientId: "example-client",
					ClientSecret: "example-secret", Operation: tc.request.GetOperation(),
				}
				reply, err := executor.OAuth(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				if reply.GetIssue().GetKind() != tc.want || reply.GetTokens().GetRefreshToken() != tc.refresh {
					t.Fatalf("answer = %v", reply)
				}
				if tc.want == unspecified && (reply.GetTokens().GetAccessToken() != "new-token" || reply.GetTokens().GetExpiresInSeconds() != 86400) {
					t.Fatalf("tokens = %v", reply.GetTokens())
				}
				if sent := vk.forms[0]; sent.Get("grant_type") != tc.grant || sent.Get("client_id") != "example-client" || sent.Get("client_secret") != "example-secret" {
					t.Fatalf("asked %v", sent)
				}
			})
		})
	}
}

func TestAMalformedTokenAnswerIsNoToken(t *testing.T) {
	for _, body := range []string{`{}`, `{"access_token":"new-token"}`, `{"access_token":"new-token","expires_in":0}`} {
		each(t, func() *service { return &service{status: 200, body: body} }, func(t *testing.T, executor integrations.Executor, _ *service) {
			t.Helper()
			_, err := executor.OAuth(t.Context(), &v1.OAuthRequest{
				ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, Account: "example-client", ClientId: "example-client", ClientSecret: "example-secret",
				Operation: &v1.OAuthRequest_ClientCredentials{ClientCredentials: &v1.OAuthClientCredentials{}},
			})
			if err == nil || strings.Contains(err.Error(), "example-secret") {
				t.Fatalf("%s: error = %v", body, err)
			}
		})
	}
}

func TestTheCheckReadsALead(t *testing.T) {
	const available, unknown, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	for name, tc := range map[string]struct {
		vk      service
		token   string
		account string
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"a new account":        {service{}, "example-token", "", available, unspecified},
		"the saved account":    {service{}, "example-token", "example-client", available, unspecified},
		"another account":      {service{}, "example-token", "other-client", refused, invalid},
		"an ended token":       {service{}, "old-token", "", refused, invalid},
		"no token":             {service{}, "", "", refused, invalid},
		"no right to leads":    {service{status: 403}, "example-token", "", refused, denied},
		"throttled":            {service{status: 429}, "example-token", "", unknown, throttled},
		"no answer":            {service{failure: errors.New("reset")}, "example-token", "", unknown, down},
		"an answer of no list": {service{status: 200, body: `{}`}, "example-token", "", unknown, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { vk := tc.vk; return &vk }, func(t *testing.T, executor integrations.Executor, _ *service) {
				t.Helper()
				reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, AccountId: tc.account, Oauth: oauth(tc.token),
				})
				if err != nil {
					t.Fatal(err)
				}
				if reply.GetAccess() != tc.access || reply.GetIssue().GetKind() != tc.issue {
					t.Fatalf("answer = %v", reply)
				}
				if tc.access == available && (reply.GetAccountId() != "example-client" || reply.GetImportStreams()[0].GetId() != "leads") {
					t.Fatalf("account = %v", reply)
				}
			})
		})
	}
}

func TestALeadSaysWhoLeftItAndWhatTheyAnswered(t *testing.T) {
	full := lead(2523, "2026-03-01 12:30:00", map[string]any{
		"first_name": "Anna", "email": "anna@example.com", "phone": "+14155550100", "birth_date": "1990-05-17", "city": "Example City", "social_media_profile": nil,
	})
	full["form_id"], full["form_name"] = 6617841, "Spring form"
	full["ad_plan_id"], full["ad_group_id"], full["banner_id"], full["vk_conversion_id"] = 11, 22, 33, "vkcid_example"
	full["answers"] = []map[string]any{
		{"block_id": "1", "question_text": "Which size?", "answer_options": []map[string]any{{"id": "1", "text": "Small"}, {"id": "2", "text": "Large"}}},
		{"block_id": "2", "question_text": "Anything else?", "answer_options": []map[string]any{{"id": "3"}}, "answer_text": "Call after six"},
		{"block_id": "3", "question_text": "Left out"},
		{"block_id": "4", "question_text": "Which size?", "answer_text": "Any\x00"},
	}
	each(t, func() *service { return &service{leads: []map[string]any{full}} }, func(t *testing.T, executor integrations.Executor, _ *service) {
		t.Helper()
		page := pageOf(t, executor, nil, nil)
		if !page.GetComplete() || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		who, what := page.GetOperations()[0].GetEvent(), page.GetOperations()[1].GetEvent()
		// 12:30 in Moscow.
		at := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
		for _, event := range []*v1.EventSourceResult{who, what} {
			if event.GetMessageId() != "lead:2523" || !event.GetOccurredAt().AsTime().Equal(at) || event.GetEmail() != "anna@example.com" || event.GetPhone() != "+14155550100" {
				t.Errorf("event = %v", event)
			}
		}
		same(t, who.GetIdentify().GetTraitsJson(), `{"email":"anna@example.com","phone":"+14155550100","firstName":"Anna"}`)
		if what.GetTrack().GetAction() != "Lead Form Submitted" || what.GetTrack().GetConsentSubmission() != nil {
			t.Errorf("track = %v", what.GetTrack())
		}
		same(t, what.GetTrack().GetPropertiesJson(), `{"leadId":"2523","formId":"6617841","formName":"Spring form","campaignId":"11","adGroupId":"22","adId":"33",
			"vkConversionId":"vkcid_example","birthDate":"1990-05-17","city":"Example City","answers":{"Which size?":"Small, Large","Which size? (2)":"Any","Anything else?":"Call after six"}}`)
	})
}

func same(t *testing.T, got []byte, want string) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		t.Fatalf("not JSON: %s", got)
	}
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	if string(left) != string(right) {
		t.Errorf("got  %s\nwant %s", left, right)
	}
}

func TestALeadIsNamedByWhatCanBeRead(t *testing.T) {
	for name, tc := range map[string]struct{ email, phone, wantEmail, wantPhone string }{
		"a phone alone":                 {"", "+1 (415) 555-0100", "", "+14155550100"},
		"a phone with the trunk prefix": {"", "8 (900) 000-00-00", "", "+79000000000"},
		"a phone without the plus":      {"", "79000000000", "", "+79000000000"},
		"a number abroad":               {"", "+84900000000", "", "+84900000000"},
		"a neighbour without the plus":  {"", "375 29 123-45-67", "", "+375291234567"},
		"ten digits":                    {"anna@example.com", "4155550100", "anna@example.com", ""},
		"an email that is none":         {"anna at example", "+14155550100", "", "+14155550100"},
		"a number abroad without plus":  {"anna@example.com", "442079460958", "anna@example.com", ""},
		"digits that cannot be Russian": {"anna@example.com", "84900000000", "anna@example.com", ""},
		"a name beside the number":      {"anna@example.com", "+49 30 123456 Max", "anna@example.com", ""},
		"an email of no real domain":    {"anna@example.com_", "+14155550100", "", "+14155550100"},
		"a phone of no known country":   {"anna@example.com", "555-0100", "anna@example.com", ""},
		"neither":                       {"anna", "555-0100", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			vk := func() *service {
				return &service{leads: []map[string]any{lead(1, "2026-03-01 12:30:00", map[string]any{"email": tc.email, "phone": tc.phone})}}
			}
			each(t, vk, func(t *testing.T, executor integrations.Executor, _ *service) {
				t.Helper()
				operation := pageOf(t, executor, nil, nil).GetOperations()[0]
				if tc.wantEmail == "" && tc.wantPhone == "" {
					if operation.GetSkipped().GetExternalId() != "1" || operation.GetSkipped().GetReason() != v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID {
						t.Fatalf("operation = %v", operation)
					}
					return
				}
				if operation.GetEvent().GetEmail() != tc.wantEmail || operation.GetEvent().GetPhone() != tc.wantPhone {
					t.Fatalf("operation = %v", operation)
				}
			})
		})
	}
}

func TestEveryLeadIsReadOnceThoughOthersComeMeanwhile(t *testing.T) {
	setup := func() *service {
		vk := &service{}
		start := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		for i := range 230 {
			// More leads of one second than a page holds, then one a second.
			at := start.Add(time.Duration(max(0, i-120)) * time.Second)
			vk.leads = append(vk.leads, lead(1000+i, at.Format(time.DateTime), person(fmt.Sprintf("lead-%d@example.com", i))))
		}
		return vk
	}
	each(t, setup, func(t *testing.T, executor integrations.Executor, vk *service) {
		t.Helper()
		var want, got []string
		for i := range 233 {
			want = append(want, fmt.Sprintf("lead:%d", 1000+i))
		}
		var checkpoint []byte
		for i := range 10 {
			page := pageOf(t, executor, nil, checkpoint)
			got = append(got, tracked(page.GetOperations())...)
			if page.GetComplete() {
				break
			}
			checkpoint = page.GetCheckpoint()
			if i < 3 {
				vk.leads = append(vk.leads, lead(1230+i, "2026-03-01 13:00:00", person("late@example.com")))
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("read %v", got)
		}
	})
}

func TestAReconciliationReadsTheLeadsOfItsPeriod(t *testing.T) {
	setup := func() *service {
		return &service{leads: []map[string]any{
			lead(1, "2026-03-01 11:59:59", person("before@example.com")), lead(2, "2026-03-01 12:00:00", person("first@example.com")),
			lead(3, "2026-03-01 12:04:59", person("last@example.com")), lead(4, "2026-03-01 12:05:00", person("after@example.com")),
		}}
	}
	each(t, setup, func(t *testing.T, executor integrations.Executor, vk *service) {
		t.Helper()
		page := pageOf(t, executor, &v1.ImportReadWindow{UpdatedFrom: "2026-03-01T09:00:00Z", UpdatedUntil: "2026-03-01T09:05:00Z"}, nil)
		if got := tracked(page.GetOperations()); !page.GetComplete() || !slices.Equal(got, []string{"lead:2", "lead:3"}) {
			t.Fatalf("read %v", got)
		}
		if asked := vk.queries[0]; asked.Get("_created_at__gte") != "2026-03-01 12:00:00" || asked.Get("_created_at__lte") != "2026-03-01 12:05:00" ||
			asked.Get("sorting") != "created_at,id" || asked.Get("limit") != "50" {
			t.Fatalf("asked %v", asked)
		}
	})
}

func TestARefusedPageNamesItsReason(t *testing.T) {
	for status, want := range map[int]v1.IssueKind{401: invalid, 403: denied, 429: throttled, 500: down} {
		each(t, func() *service { return &service{status: status} }, func(t *testing.T, executor integrations.Executor, _ *service) {
			t.Helper()
			if page := pageOf(t, executor, nil, nil); page.GetIssue().GetKind() != want || page.GetComplete() {
				t.Fatalf("%d: page = %v", status, page)
			}
		})
	}
}

func TestAPageThatSaysNoLeadsIsAnError(t *testing.T) {
	read := func(vk *service, checkpoint string) error {
		_, err := vkads.New(&http.Client{Transport: vk}).ImportStreams.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			AccountId: "example-client", Oauth: oauth("example-token"), StreamId: "leads", Checkpoint: []byte(checkpoint),
		})
		return err
	}
	for _, body := range []string{
		`{"items":[{"id":"1","created_at":"yesterday"}]}`, `{"items":[{"created_at":"2026-03-01 12:00:00"}]}`,
		`{"items":[{"id":"2","created_at":"2026-03-01 12:00:01"},{"id":"1","created_at":"2026-03-01 12:00:00"}]}`,
	} {
		if err := read(&service{status: 200, body: body}, ""); err == nil {
			t.Errorf("%s was read", body)
		}
	}
	for _, checkpoint := range []string{`no`, `{"f":"yesterday"}`, `{"f":"2026-03-01 12:00:00","o":-1}`} {
		if err := read(&service{}, checkpoint); err == nil {
			t.Errorf("the position %s was taken", checkpoint)
		}
	}
}
