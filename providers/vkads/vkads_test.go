package vkads_test

import (
	"context"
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
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/vkads"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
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

	token = "example-token"

	askToken = "POST /api/v2/oauth2/token.json"
	getLeads = "GET /api/v1/lead_ads/leads.json"
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

// issueOf is an issue of a kind, nil for none.
func issueOf(kind v1.IssueKind) *v1.Issue {
	if kind == unspecified {
		return nil
	}
	return &v1.Issue{Kind: kind}
}

// service is VK Ads: it answers the token requests with one reply and lists the leads as documented.
type service struct {
	status  int
	body    string
	failure error
	// before runs when a call comes in.
	before  func()
	leads   []object
	calls   []string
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
	call := req.Method + " " + req.URL.Path
	if req.URL.Scheme != "https" || req.URL.Host != "ads.vk.ru" || (call != askToken && call != getLeads) {
		s.calls = append(s.calls, "unexpected "+req.Method+" "+req.URL.Host)
		return answer(http.StatusTeapot, "")
	}
	s.calls = append(s.calls, call)
	if s.before != nil {
		s.before()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if s.failure != nil {
		return nil, s.failure
	}
	if call == askToken {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		s.forms = append(s.forms, req.PostForm)
		return answer(s.status, s.body)
	}
	if req.Header.Get("Authorization") != "Bearer "+token {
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
	created := func(l object) string { return l["created_at"].(string) }
	found := slices.DeleteFunc(append([]object{}, s.leads...), func(l object) bool {
		until := query.Get("_created_at__lte")
		return created(l) < query.Get("_created_at__gte") || until != "" && created(l) > until
	})
	slices.SortStableFunc(found, func(a, b object) int { return strings.Compare(created(a), created(b)) })
	total := len(found)
	found = found[min(offset, total):min(offset+limit, total)]
	return jsontest.Of(object{"count": total, "offset": offset, "limit": limit, "items": found})
}

// each runs a test against the adapter embedded and over gRPC, with a VK Ads of its own.
func each(t *testing.T, open func() *service, run func(t *testing.T, executor integrations.Executor, vk *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			vk := open()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(vkads.New(&http.Client{Transport: vk})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, vk)
		})
	}
}

func account(token string) *v1.Account {
	return &v1.Account{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, Id: "example-client",
		Access: &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: token}},
	}
}

// keys is the account as it authorizes, by its own client.
func keys(id, client, secret string) *v1.Account {
	return &v1.Account{
		ProviderId: vkads.ID, SettingsVersion: vkads.SettingsVersion, Id: id,
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: client, ClientSecret: secret}},
	}
}

func lead(id int, created string, contact object) object {
	return object{"id": strconv.Itoa(id), "created_at": created, "contact_info": contact}
}

func person(email string) object { return object{"email": email} }

func pageRequest(window *v1.ImportReadWindow, checkpoint []byte) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: account(token), StreamId: "leads", SyncMode: "backfill", Window: window, Checkpoint: checkpoint,
	}
}

func pageOf(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, checkpoint []byte) *v1.ReadImportPageResponse {
	t.Helper()
	reply, err := executor.ReadImportPage(t.Context(), pageRequest(window, checkpoint))
	require.NoError(t, err)
	return reply
}

// tracked are the message ids of the events of the operations.
func tracked(operations []*v1.ImportOperation) []string {
	return lo.FilterMap(operations, func(operation *v1.ImportOperation, _ int) (string, bool) {
		return operation.GetEvent().GetMessageId(), operation.GetEvent().GetTrack() != nil
	})
}

// issuing and refreshing are the two ways to a token.
func issuing(account *v1.Account) *v1.OAuthRequest {
	return &v1.OAuthRequest{Account: account, Operation: &v1.OAuthRequest_ClientCredentials{ClientCredentials: &v1.OAuthClientCredentials{}}}
}

func refreshing(account *v1.Account) *v1.OAuthRequest {
	return &v1.OAuthRequest{Account: account, Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{RefreshToken: "kept-refresh"}}}
}

func TestTheKeysBringATokenAndARefreshReplacesIt(t *testing.T) {
	tokens := func(lifetime any, refresh string) string {
		return jsontest.Of(object{
			"access_token": "new-token", "token_type": "bearer", "scope": "read_ads,read_payments", "expires_in": lifetime, "refresh_token": refresh,
		})
	}
	issuedForm := url.Values{"grant_type": {"client_credentials"}, "client_id": {"example-client"}, "client_secret": {"example-secret"}}
	refreshedForm := url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"kept-refresh"}, "client_id": {"example-client"}, "client_secret": {"example-secret"},
	}
	for name, tc := range map[string]struct {
		request func(*v1.Account) *v1.OAuthRequest
		form    url.Values
		status  int
		body    string
		want    v1.IssueKind
		refresh string
	}{
		"issued, with a lifetime in quotes":     {issuing, issuedForm, 200, tokens("86400", "new-refresh"), unspecified, "new-refresh"},
		"refreshed":                             {refreshing, refreshedForm, 200, tokens(86400, "new-refresh"), unspecified, "new-refresh"},
		"refreshed with the same refresh token": {refreshing, refreshedForm, 200, tokens(86400, ""), unspecified, "kept-refresh"},
		"at the limit of tokens":                {issuing, issuedForm, 403, "", setup, ""},
		"wrong keys":                            {issuing, issuedForm, 401, `{"code":"invalid_client","message":"Invalid client id or secret provided"}`, invalid, ""},
		"a refresh token that ended":            {refreshing, refreshedForm, 401, `{"code":"invalid_token","message":"Unknown access token"}`, invalid, ""},
		"a refresh that is forbidden":           {refreshing, refreshedForm, 403, "", denied, ""},
		"a refresh that is malformed":           {refreshing, refreshedForm, 400, "", invalid, ""},
		"throttled":                             {issuing, issuedForm, 429, "", throttled, ""},
		"an address that is not there":          {refreshing, refreshedForm, 404, "", rejected, ""},
		"down":                                  {refreshing, refreshedForm, 502, "<html>", down, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{status: tc.status, body: tc.body} }, func(t *testing.T, executor integrations.Executor, vk *service) {
				reply, err := executor.OAuth(t.Context(), tc.request(keys("example-client", "example-client", "example-secret")))
				require.NoError(t, err)
				want := &v1.OAuthResponse{Issue: issueOf(tc.want)}
				if tc.want == unspecified {
					want.Tokens = &v1.OAuthTokens{AccessToken: "new-token", RefreshToken: tc.refresh, ExpiresInSeconds: 86400}
				}
				assert.Empty(t, cmp.Diff(want, reply, protocmp.Transform()))
				assert.Equal(t, []string{askToken}, vk.calls)
				assert.Equal(t, []url.Values{tc.form}, vk.forms)
			})
		})
	}
}

func TestKeysThatAreNotWholeAskForNoToken(t *testing.T) {
	revocation := func(account *v1.Account) *v1.OAuthRequest {
		return &v1.OAuthRequest{Account: account, Operation: &v1.OAuthRequest_Revoke{Revoke: &v1.OAuthRevoke{}}}
	}
	for name, tc := range map[string]struct {
		request *v1.OAuthRequest
		want    v1.IssueKind
	}{
		"no client ID":            {issuing(keys("example-client", "", "example-secret")), invalid},
		"no secret":               {issuing(keys("example-client", "example-client", "")), invalid},
		"a refresh with no keys":  {refreshing(keys("example-client", "example-client", "")), invalid},
		"keys of another account": {issuing(keys("another-client", "example-client", "example-secret")), invalid},
		// VK Ads revokes only every token of an account at once.
		"a revocation": {revocation(keys("example-client", "example-client", "example-secret")), unsupported},
	} {
		t.Run(name, func(t *testing.T) {
			tokens := jsontest.Of(object{"access_token": "new-token", "refresh_token": "new-refresh", "expires_in": 86400})
			each(t, func() *service { return &service{status: 200, body: tokens} }, func(t *testing.T, executor integrations.Executor, vk *service) {
				reply, err := executor.OAuth(t.Context(), tc.request)
				require.NoError(t, err)
				assert.Empty(t, cmp.Diff(&v1.OAuthResponse{Issue: issueOf(tc.want)}, reply, protocmp.Transform()))
				assert.Empty(t, vk.calls)
			})
		})
	}
}

func TestAMalformedTokenAnswerIsNoToken(t *testing.T) {
	for name, body := range map[string]string{
		"nothing":             `{}`,
		"no lifetime":         `{"access_token":"new-token"}`,
		"a lifetime of zero":  `{"access_token":"new-token","expires_in":0}`,
		"a lifetime too long": `{"access_token":"new-token","expires_in":99999999999999999999}`,
		"a negative lifetime": `{"access_token":"new-token","expires_in":-1}`,
		"no token":            `{"refresh_token":"new-refresh","expires_in":86400}`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{status: 200, body: body} }, func(t *testing.T, executor integrations.Executor, vk *service) {
				_, err := executor.OAuth(t.Context(), issuing(keys("example-client", "example-client", "example-secret")))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.NotContains(t, err.Error(), "example-secret")
				assert.Equal(t, []string{askToken}, vk.calls)
			})
		})
	}
}

func TestTheCheckReadsALead(t *testing.T) {
	const available, unknown, refused = v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN, v1.CheckState_CHECK_STATE_UNAVAILABLE
	for name, tc := range map[string]struct {
		vk     service
		token  string
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"an account":           {service{}, token, available, unspecified},
		"an ended token":       {service{}, "old-token", refused, invalid},
		"no token":             {service{}, "", refused, invalid},
		"no right to leads":    {service{status: 403}, token, refused, denied},
		"throttled":            {service{status: 429}, token, unknown, throttled},
		"no answer":            {service{failure: errors.New("reset")}, token, unknown, down},
		"an answer of no list": {service{status: 200, body: `{}`}, token, unknown, down},
		"a list of null":       {service{status: 200, body: `{"items":null}`}, token, unknown, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { vk := tc.vk; return &vk }, func(t *testing.T, executor integrations.Executor, vk *service) {
				reply, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(tc.token)})
				require.NoError(t, err)
				want := &v1.CheckConnectionResponse{Access: tc.access, Issue: issueOf(tc.issue)}
				if tc.access == available {
					want.AccountId, want.ImportStreams = "example-client", []*v1.ResourceAccess{{Id: "leads", Availability: available}}
					assert.Equal(t, []url.Values{{"limit": {"1"}}}, vk.queries)
				}
				assert.Empty(t, cmp.Diff(want, reply, protocmp.Transform()))
				if tc.token == "" {
					assert.Empty(t, vk.calls)
				} else {
					assert.Equal(t, []string{getLeads}, vk.calls)
				}
			})
		})
	}
}

// operationsOf is what one lead says: who left it, and that it was left. Its JSON is compared apart.
func operationsOf(id, email, phone string, at time.Time) []*v1.ImportOperation {
	event := func(call v1.EventSourceCall) *v1.EventSourceResult {
		return &v1.EventSourceResult{Call: call, MessageId: "lead:" + id, OccurredAt: timestamppb.New(at), Email: email, Phone: phone}
	}
	who, what := event(v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY), event(v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK)
	who.Operation = &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}}
	what.Operation = &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Lead Form Submitted"}}
	return []*v1.ImportOperation{
		{Effect: &v1.ImportOperation_Event{Event: who}}, {Effect: &v1.ImportOperation_Event{Event: what}},
	}
}

// withoutJSON leaves the JSON of an event out of a comparison.
func withoutJSON() cmp.Option {
	return cmp.Options{
		protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json"), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json"),
	}
}

func TestALeadSaysWhoLeftItAndWhatTheyAnswered(t *testing.T) {
	full := lead(2523, "2026-03-01 12:30:00", object{
		"first_name": "Anna", "email": "anna@example.com", "phone": "+14155550100", "birth_date": "1990-05-17", "city": "Example City", "social_media_profile": nil,
	})
	maps.Copy(full, object{
		"form_id": 6617841, "form_name": "Spring form", "ad_plan_id": 11, "ad_group_id": 22, "banner_id": 33, "vk_conversion_id": "vkcid_example",
		"answers": list{
			object{"block_id": "1", "question_text": "Which size?", "answer_options": list{object{"id": "1", "text": "Small"}, object{"id": "2", "text": "Large"}}},
			object{"block_id": "2", "question_text": "Anything else?", "answer_options": list{object{"id": "3"}}, "answer_text": "Call after six"},
			object{"block_id": "3", "question_text": "Left out"},
			object{"block_id": "4", "question_text": "Which size?", "answer_text": "Any\x00"},
			object{"block_id": "5", "answer_text": "An answer to nothing"},
		},
	})
	each(t, func() *service { return &service{leads: []object{full}} }, func(t *testing.T, executor integrations.Executor, _ *service) {
		page := pageOf(t, executor, nil, nil)
		// 12:30 in Moscow.
		at := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
		want := &v1.ReadImportPageResponse{Complete: true, Operations: operationsOf("2523", "anna@example.com", "+14155550100", at)}
		assert.Empty(t, cmp.Diff(want, page, withoutJSON()))
		require.Len(t, page.GetOperations(), 2)
		jsontest.Same(t, page.GetOperations()[0].GetEvent().GetIdentify().GetTraitsJson(), `{"email":"anna@example.com","phone":"+14155550100","firstName":"Anna"}`)
		jsontest.Same(t, page.GetOperations()[1].GetEvent().GetTrack().GetPropertiesJson(), `{"leadId":"2523","formId":"6617841","formName":"Spring form",
			"campaignId":"11","adGroupId":"22","adId":"33","vkConversionId":"vkcid_example","birthDate":"1990-05-17","city":"Example City",
			"answers":{"Which size?":"Small, Large","Which size? (2)":"Any","Anything else?":"Call after six"}}`)
	})
}

func TestALeadWithoutAnswersNamesNone(t *testing.T) {
	short := lead(1, "2026-03-01 12:30:00", object{"email": "anna@example.com", "social_media_profile": "https://example.com/anna"})
	each(t, func() *service { return &service{leads: []object{short}} }, func(t *testing.T, executor integrations.Executor, _ *service) {
		operations := pageOf(t, executor, nil, nil).GetOperations()
		require.Len(t, operations, 2)
		jsontest.Same(t, operations[1].GetEvent().GetTrack().GetPropertiesJson(), `{"leadId":"1","socialProfile":"https://example.com/anna"}`)
	})
}

func TestTheAnswersOfALeadAreBounded(t *testing.T) {
	long := lead(1, "2026-03-01 12:30:00", object{"email": "anna@example.com", "first_name": strings.Repeat("я", 65)})
	answers, want := list{object{"question_text": strings.Repeat("ю", 101), "answer_text": strings.Repeat("э", 201)}}, object{strings.Repeat("ю", 100): strings.Repeat("э", 200)}
	for i := range 60 {
		question := fmt.Sprintf("Question %d", i)
		answers = append(answers, object{"question_text": question, "answer_text": "Yes"})
		if i < 49 {
			want[question] = "Yes"
		}
	}
	long["answers"] = answers
	each(t, func() *service { return &service{leads: []object{long}} }, func(t *testing.T, executor integrations.Executor, _ *service) {
		operations := pageOf(t, executor, nil, nil).GetOperations()
		require.Len(t, operations, 2)
		jsontest.Same(t, operations[0].GetEvent().GetIdentify().GetTraitsJson(), jsontest.Of(object{"email": "anna@example.com", "firstName": strings.Repeat("я", 64)}))
		jsontest.Same(t, operations[1].GetEvent().GetTrack().GetPropertiesJson(), jsontest.Of(object{"leadId": "1", "answers": want}))
	})
}

func TestALeadIsNamedByWhatCanBeRead(t *testing.T) {
	// 254 bytes is the longest address.
	longest := strings.Repeat("a", 242) + "@example.com"
	for name, tc := range map[string]struct{ email, phone, wantEmail, wantPhone string }{
		"a phone alone":                 {"", "+1 (415) 555-0100", "", "+14155550100"},
		"a phone with the trunk prefix": {"", "8 (900) 000-00-00", "", "+79000000000"},
		"a phone without the plus":      {"", "79000000000", "", "+79000000000"},
		"a number abroad":               {"", "+84900000000", "", "+84900000000"},
		"a neighbour without the plus":  {"", "375 29 123-45-67", "", "+375291234567"},
		"ten digits":                    {"anna@example.com", "4155550100", "anna@example.com", ""},
		"an email that is none":         {"anna at example", "+14155550100", "", "+14155550100"},
		"an email beside a name":        {"Anna <anna@example.com>", "+14155550100", "", "+14155550100"},
		"an email in quotes":            {`"anna"@example.com`, "+14155550100", "", "+14155550100"},
		"the longest email":             {longest, "", longest, ""},
		"an email too long":             {"a" + longest, "+14155550100", "", "+14155550100"},
		"a number abroad without plus":  {"anna@example.com", "442079460958", "anna@example.com", ""},
		"digits that cannot be Russian": {"anna@example.com", "84900000000", "anna@example.com", ""},
		"a name beside the number":      {"anna@example.com", "+49 30 123456 Max", "anna@example.com", ""},
		"an email of no real domain":    {"anna@example.com_", "+14155550100", "", "+14155550100"},
		"a phone of no known country":   {"anna@example.com", "555-0100", "anna@example.com", ""},
		"neither":                       {"anna", "555-0100", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			open := func() *service {
				return &service{leads: []object{lead(1, "2026-03-01 12:30:00", object{"email": tc.email, "phone": tc.phone})}}
			}
			each(t, open, func(t *testing.T, executor integrations.Executor, _ *service) {
				want := operationsOf("1", tc.wantEmail, tc.wantPhone, time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC))
				if tc.wantEmail == "" && tc.wantPhone == "" {
					want = []*v1.ImportOperation{{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
						ExternalId: "1", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
					}}}}
				}
				assert.Empty(t, cmp.Diff(want, pageOf(t, executor, nil, nil).GetOperations(), withoutJSON()))
			})
		})
	}
}

func TestEveryLeadIsReadOnceThoughOthersComeMeanwhile(t *testing.T) {
	open := func() *service {
		vk := &service{}
		start := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		for i := range 230 {
			// More leads of one second than a page holds, then one a second.
			at := start.Add(time.Duration(max(0, i-120)) * time.Second)
			vk.leads = append(vk.leads, lead(1000+i, at.Format(time.DateTime), person(fmt.Sprintf("lead-%d@example.com", i))))
		}
		return vk
	}
	each(t, open, func(t *testing.T, executor integrations.Executor, vk *service) {
		want := lo.Times(233, func(i int) string { return fmt.Sprintf("lead:%d", 1000+i) })
		var got []string
		var checkpoint []byte
		complete := false
		for i := range 10 {
			page := pageOf(t, executor, nil, checkpoint)
			got = append(got, tracked(page.GetOperations())...)
			if complete = page.GetComplete(); complete {
				break
			}
			checkpoint = page.GetCheckpoint()
			if i < 3 {
				vk.leads = append(vk.leads, lead(1230+i, "2026-03-01 13:00:00", person("late@example.com")))
			}
		}
		assert.True(t, complete)
		assert.Equal(t, want, got)
	})
}

func TestAReconciliationReadsTheLeadsOfItsPeriod(t *testing.T) {
	leads := []object{
		lead(1, "2026-03-01 11:59:59", person("before@example.com")), lead(2, "2026-03-01 12:00:00", person("first@example.com")),
		lead(3, "2026-03-01 12:04:59", person("last@example.com")), lead(4, "2026-03-01 12:05:00", person("after@example.com")),
	}
	for name, tc := range map[string]struct {
		window *v1.ImportReadWindow
		query  url.Values
		want   []string
	}{
		"changes": {
			&v1.ImportReadWindow{UpdatedFrom: "2026-03-01T09:00:00Z", UpdatedUntil: "2026-03-01T09:05:00Z"},
			url.Values{"_created_at__gte": {"2026-03-01 12:00:00"}, "_created_at__lte": {"2026-03-01 12:05:00"}}, []string{"lead:2", "lead:3"},
		},
		// VK Ads is asked by whole seconds, so the lead of the first one comes too early.
		"changes within a second": {
			&v1.ImportReadWindow{UpdatedFrom: "2026-03-01T09:00:00.5Z", UpdatedUntil: "2026-03-01T09:05:00.5Z"},
			url.Values{"_created_at__gte": {"2026-03-01 12:00:00"}, "_created_at__lte": {"2026-03-01 12:05:00"}}, []string{"lead:3", "lead:4"},
		},
		"the past": {
			&v1.ImportReadWindow{OccurredBefore: "2026-03-01T09:00:00Z"}, url.Values{"_created_at__lte": {"2026-03-01 12:00:00"}}, []string{"lead:1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { return &service{leads: leads} }, func(t *testing.T, executor integrations.Executor, vk *service) {
				page := pageOf(t, executor, tc.window, nil)
				assert.True(t, page.GetComplete())
				assert.Equal(t, tc.want, tracked(page.GetOperations()))
				asked := url.Values{"sorting": {"created_at,id"}, "limit": {"50"}, "offset": {"0"}}
				maps.Copy(asked, tc.query)
				assert.Equal(t, []url.Values{asked}, vk.queries)
			})
		})
	}
}

func TestARefusedPageNamesItsReason(t *testing.T) {
	for name, tc := range map[string]struct {
		vk   service
		want v1.IssueKind
	}{
		"401":            {service{status: 401}, invalid},
		"403":            {service{status: 403}, denied},
		"429":            {service{status: 429}, throttled},
		"500":            {service{status: 500}, down},
		"no answer":      {service{failure: errors.New("reset")}, down},
		"no list":        {service{status: 200, body: `{}`}, down},
		"a list of null": {service{status: 200, body: `{"items":null}`}, down},
		"a value of no text": {
			service{status: 200, body: `{"items":[{"id":"1","created_at":"2026-03-01 12:00:00","form_id":{}}]}`}, down,
		},
		"a number for it": {service{status: 200, body: `{"items":1}`}, down},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service { vk := tc.vk; return &vk }, func(t *testing.T, executor integrations.Executor, vk *service) {
				page := pageOf(t, executor, nil, nil)
				assert.Empty(t, cmp.Diff(&v1.ReadImportPageResponse{Issue: issueOf(tc.want)}, page, protocmp.Transform()))
				assert.Equal(t, []string{getLeads}, vk.calls)
			})
		})
	}
	t.Run("no token", func(t *testing.T) {
		each(t, func() *service { return &service{} }, func(t *testing.T, executor integrations.Executor, vk *service) {
			request := pageRequest(nil, nil)
			request.Account = account("")
			page, err := executor.ReadImportPage(t.Context(), request)
			require.NoError(t, err)
			assert.Empty(t, cmp.Diff(&v1.ReadImportPageResponse{Issue: issueOf(invalid)}, page, protocmp.Transform()))
			assert.Empty(t, vk.calls)
		})
	})
}

func TestAPageThatSaysNoLeadsIsAnError(t *testing.T) {
	for name, tc := range map[string]struct {
		body, checkpoint string
		window           *v1.ImportReadWindow
	}{
		"a lead of no time":               {body: `{"items":[{"id":"1","created_at":"yesterday"}]}`},
		"a lead of no ID":                 {body: `{"items":[{"created_at":"2026-03-01 12:00:00"}]}`},
		"leads out of order":              {body: `{"items":[{"id":"2","created_at":"2026-03-01 12:00:01"},{"id":"1","created_at":"2026-03-01 12:00:00"}]}`},
		"a position that is none":         {checkpoint: `no`, window: &v1.ImportReadWindow{UpdatedFrom: "2026-03-01T09:00:00Z", UpdatedUntil: "2026-03-01T09:05:00Z"}},
		"a position of no time":           {checkpoint: `{"f":"yesterday"}`},
		"a position before the first":     {checkpoint: `{"f":"2026-03-01 12:00:00","o":-1}`},
		"a period that begins at no time": {window: &v1.ImportReadWindow{UpdatedFrom: "yesterday", UpdatedUntil: "2026-03-01T09:05:00Z"}},
		"a period that ends at no time":   {window: &v1.ImportReadWindow{UpdatedFrom: "2026-03-01T09:05:00Z", UpdatedUntil: "tomorrow"}},
	} {
		t.Run(name, func(t *testing.T) {
			// A position and a period are read before VK Ads is asked.
			status, calls := 0, []string(nil)
			if tc.body != "" {
				status, calls = 200, []string{getLeads}
			}
			open := func() *service { return &service{status: status, body: tc.body} }
			request := pageRequest(tc.window, []byte(tc.checkpoint))
			t.Run("adapter", func(t *testing.T) {
				vk := open()
				_, err := vkads.New(&http.Client{Transport: vk}).ImportStreams.ReadImportPage(t.Context(), request)
				require.EqualError(t, err, "invalid VK Ads response")
				assert.Equal(t, calls, vk.calls)
			})
			each(t, open, func(t *testing.T, executor integrations.Executor, vk *service) {
				_, err := executor.ReadImportPage(t.Context(), request)
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, calls, vk.calls)
			})
		})
	}
}

// Over gRPC a caller that cancels waits for no answer, so the registry is called by itself. An error of the call is no
// word of VK Ads about the account, and no end of its leads.
func TestACancelledCallHasNoAnswer(t *testing.T) {
	for name, ask := range map[string]func(context.Context, *executor.Registry) error{
		"a token": func(ctx context.Context, registry *executor.Registry) error {
			_, err := registry.OAuth(ctx, issuing(keys("example-client", "example-client", "example-secret")))
			return err
		},
		"a check": func(ctx context.Context, registry *executor.Registry) error {
			_, err := registry.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: account(token)})
			return err
		},
		"a page": func(ctx context.Context, registry *executor.Registry) error {
			_, err := registry.ReadImportPage(ctx, pageRequest(nil, nil))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			vk := &service{before: cancel}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(vkads.New(&http.Client{Transport: vk})))
			require.ErrorIs(t, ask(ctx, registry), context.Canceled)
			assert.Len(t, vk.calls, 1)
		})
	}
}
