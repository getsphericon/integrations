package metaleads_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/getsphericon/integrations/providers/metaleads"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	appSecret = "example-app-secret"
	address   = "https://example.com/hooks/connections/key"
	appToken  = "2002|" + appSecret
	userToken = "example-user-token"
	pageToken = "example-page-token"

	getPage  = "GET /1001"
	getForms = "GET /1001/leadgen_forms"
	getLeads = "GET /3003/leads"
	getForm  = "GET /3003"
	getLead  = "GET /4004"
	getHooks = "GET /2002/subscriptions"
	addHook  = "POST /2002/subscriptions"
	endHook  = "DELETE /2002/subscriptions"
	install  = "POST /1001/subscribed_apps"
	remove   = "DELETE /1001/subscribed_apps"
)

var (
	credentials  = map[string]string{"pageId": "1001", "accessToken": userToken}
	verification = map[string]string{"appId": "2002", "appSecret": appSecret}
	tokens       = map[string]string{getPage: userToken, getHooks: appToken, addHook: appToken, endHook: appToken}
)

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type sent struct {
	call   string
	params url.Values
}

// graph answers "METHOD /path" and refuses a call made with another token than Meta would take.
type graph struct {
	answers map[string]string
	// refusals are the error codes of a call, with a status when one goes before the code, as in "403 368", or "down".
	refusals map[string]string
	sent     []sent
	// onRegister runs while Meta handles the registration of an address.
	onRegister func(params url.Values)
	// token is the one Meta takes for what belongs to the Page, pageToken when empty.
	token string
	// adless refuses the fields of the ad, as a token without access to the ads is.
	adless bool
}

func (g *graph) RoundTrip(req *http.Request) (*http.Response, error) {
	path, versioned := strings.CutPrefix(req.URL.Path, "/v27.0")
	call := req.Method + " " + path
	want := pageToken
	if g.token != "" {
		want = g.token
	}
	if token, ok := tokens[call]; ok {
		want = token
	}
	if req.URL.Scheme != "https" || req.URL.Host != "graph.facebook.com" || !versioned || req.Header.Get("Authorization") != "Bearer "+want {
		g.sent = append(g.sent, sent{"unexpected " + req.Method + " " + req.URL.Host, nil})
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	params := req.URL.Query()
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		params, _ = url.ParseQuery(string(body))
	}
	g.sent = append(g.sent, sent{call, params})
	if call == addHook && g.onRegister != nil {
		g.onRegister(params)
	}
	refusal := g.refusals[call]
	if g.adless && strings.Contains(params.Get("fields"), "ad_name") {
		refusal = "200"
	}
	status, answer := http.StatusOK, g.answers[call+"?after="+params.Get("after")]
	if answer == "" {
		answer = g.answers[call]
	}
	switch {
	case refusal == "down":
		status, answer = http.StatusBadGateway, "<html>"
	case refusal != "":
		status = http.StatusBadRequest
		if other, code, ok := strings.Cut(refusal, " "); ok {
			status, _ = strconv.Atoi(other)
			refusal = code
		}
		answer = jsontest.Of(object{"error": object{"message": "private", "code": json.Number(refusal)}})
	case answer == "":
		answer = `{"success":true}`
	}
	if status == http.StatusOK {
		answer = selected(answer, params.Get("fields"))
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// selected keeps the fields of an answer that were asked for, as Meta does.
func selected(answer, fields string) string {
	var body any
	if fields == "" || json.Unmarshal([]byte(answer), &body) != nil {
		return answer
	}
	tree, _ := fieldTree(fields)
	if answer, ok := body.(object); ok && answer["data"] != nil {
		answer["data"] = prune(answer["data"], tree)
	} else {
		body = prune(body, tree)
	}
	return jsontest.Of(body)
}

type tree map[string]tree

// fieldTree reads "a,b{c,d}" and returns what follows its closing brace.
func fieldTree(fields string) (tree, string) {
	result := tree{}
	for fields != "" {
		end := strings.IndexAny(fields, ",{}")
		if end < 0 {
			result[fields] = nil
			return result, ""
		}
		name, mark, rest := fields[:end], fields[end], fields[end+1:]
		var nested tree
		if mark == '{' {
			nested, rest = fieldTree(rest)
		}
		if name != "" {
			result[name] = nested
		}
		if mark == '}' {
			return result, rest
		}
		fields = rest
	}
	return result, ""
}

func prune(value any, fields tree) any {
	switch value := value.(type) {
	case list:
		for i := range value {
			value[i] = prune(value[i], fields)
		}
	case object:
		for name := range value {
			nested, asked := fields[name]
			switch {
			case !asked:
				delete(value, name)
			case nested != nil:
				value[name] = prune(value[name], nested)
			}
		}
	}
	return value
}

func (g *graph) calls() []string {
	var calls []string
	for _, request := range g.sent {
		calls = append(calls, request.call)
	}
	return calls
}

var (
	boxes = json.RawMessage(`[{"key":"news","text":"Send me news by email","is_required":false,"is_checked_by_default":false},
		{"key":"terms","text":"I accept the terms","is_checked_by_default":false},
		{"key":"offers","text":"Send me offers","is_required":false,"is_checked_by_default":true}]`)
	pageBody = jsontest.Of(object{"id": "1001", "name": "Example Bakery", "access_token": pageToken})
	formBody = jsontest.Of(object{
		"id": "3003", "name": "Spring form", "status": "ACTIVE", "legal_content": asking(boxes),
		"questions": list{
			object{"key": "your_email", "type": "EMAIL"}, object{"key": "full_name", "type": "FULL_NAME"},
			object{"key": "phone_number", "type": "PHONE"}, object{"key": "cake", "type": "CUSTOM"},
		},
	})
)

const leadBody = `{"id":"4004","created_time":"2026-12-01T10:00:00+0000","form_id":"3003",
	"ad_id":"5005","ad_name":"Cakes","campaign_id":"6006","campaign_name":"Spring","platform":"ig","is_organic":false,
	"field_data":[{"name":"your_email","values":["ada@example.com"]},{"name":"full_name","values":["Ada King Lovelace"]},
		{"name":"phone_number","values":["+44 20 7946 0958"]},{"name":"cake","values":["Lemon","Plum"]},{"name":"empty","values":[]}],
	"custom_disclaimer_responses":[{"checkbox_key":"news","is_checked":"1"},{"checkbox_key":"terms","is_checked":"1"},{"checkbox_key":"offers","is_checked":"1"}]}`

// asking is the legal content of a form with these checkboxes.
func asking(checkboxes any) object {
	return object{"custom_disclaimer": object{"checkboxes": checkboxes}}
}

// dataOf is a list as Meta answers it.
func dataOf(rows ...any) string { return jsontest.Of(object{"data": append(list{}, rows...)}) }

func answers() map[string]string {
	return map[string]string{
		getPage: pageBody, getForm: formBody, getLead: leadBody, getLeads: `{"data":[{"id":"4004"}]}`,
		getForms: dataOf(json.RawMessage(formBody)), getHooks: `{"data":[]}`,
	}
}

func plain() *graph { return &graph{} }

// answering opens a Graph API that has another answer to one call.
func answering(call, answer string) func() *graph {
	return func() *graph {
		g := &graph{answers: answers()}
		g.answers[call] = answer
		return g
	}
}

// each runs a test against the adapter embedded and over gRPC, with a Graph API of its own.
func each(t *testing.T, open func() *graph, run func(t *testing.T, executor integrations.Executor, g *graph)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			g := open()
			if g.answers == nil {
				g.answers = answers()
			}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(metaleads.New(&http.Client{Transport: g})))
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, g)
		})
	}
}

func accountOf(page string) *v1.Account {
	return &v1.Account{ProviderId: metaleads.ID, SettingsVersion: metaleads.SettingsVersion, Id: page, Access: integrations.ByCredentials(credentials)}
}

func check(t *testing.T, executor integrations.Executor, version uint32, credentials map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: version, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func TestTheCheckReadsThePage(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		refusal string
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"an expired token":    {"190", unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"an unknown Page":     {"100", unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a limit of the Page": {"80001", unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"an outage":           {"down", unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"an odd refusal":      {"9999", unknown, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"no code":             {"403 0", unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph { return &graph{refusals: map[string]string{getPage: test.refusal}} },
				func(t *testing.T, executor integrations.Executor, g *graph) {
					report := check(t, executor, metaleads.SettingsVersion, credentials)
					assert.Equal(t, test.access, report.GetAccess())
					assert.Equal(t, test.issue, report.GetIssue().GetKind())
					assert.Empty(t, report.GetAccountId())
					assert.Empty(t, report.GetSubscriptionTopics())
					assert.Equal(t, []string{getPage}, g.calls())
				})
		})
	}
}

func TestAnAnswerWithoutThePageIsNoPage(t *testing.T) {
	each(t, answering(getPage, `{}`), func(t *testing.T, executor integrations.Executor, g *graph) {
		report := check(t, executor, metaleads.SettingsVersion, credentials)
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, report.GetAccess())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
		assert.Equal(t, []string{getPage}, g.calls())
	})
}

// The Page has answered, so what its forms and leads answer is said of their topic alone.
func TestTheCheckTellsWhetherLeadsCanBeRead(t *testing.T) {
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	all := []string{getPage, getForms, getLeads}
	for name, test := range map[string]struct {
		call, answer, refusal string
		leads                 v1.CheckState
		issue                 v1.IssueKind
		calls                 []string
	}{
		"all is allowed":            {"", "", "", available, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, all},
		"no form yet":               {getForms, `{"data":[]}`, "", available, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, all[:2]},
		"no access to forms":        {getForms, "", "200", unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, all[:2]},
		"no access to leads":        {getLeads, "", "10", unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, all},
		"a limit of the leads":      {getLeads, "", "80005", unknown, v1.IssueKind_ISSUE_KIND_THROTTLED, all},
		"no list of forms":          {getForms, `{}`, "", unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all[:2]},
		"no list of leads":          {getLeads, `{}`, "", unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all},
		"a form whose id is a path": {getForms, `{"data":[{"id":"../3003"}]}`, "", unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, all[:2]},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := &graph{answers: answers(), refusals: map[string]string{test.call: test.refusal}}
				if test.answer != "" {
					g.answers[test.call] = test.answer
				}
				return g
			}, func(t *testing.T, executor integrations.Executor, g *graph) {
				report := check(t, executor, metaleads.SettingsVersion, credentials)
				assert.Equal(t, available, report.GetAccess())
				assert.Nil(t, report.GetIssue())
				assert.Equal(t, "1001", report.GetAccountId())
				require.Len(t, report.GetSubscriptionTopics(), 1)
				topic := report.GetSubscriptionTopics()[0]
				assert.Equal(t, "leads", topic.GetId())
				assert.Equal(t, test.leads, topic.GetAvailability())
				assert.Equal(t, test.issue, topic.GetIssue().GetKind())
				assert.Equal(t, test.calls, g.calls())
			})
		})
	}
}

func TestAnAccountWithoutAPageOrATokenIsNotCalled(t *testing.T) {
	for name, credentials := range map[string]map[string]string{
		"a Page that is no id": {"pageId": "me", "accessToken": userToken}, "no token": {"pageId": "1001"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
				report := check(t, executor, metaleads.SettingsVersion, credentials)
				assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
				assert.Empty(t, g.calls())
			})
		})
	}
}

// A token of the Page itself reads the Page and gets no other one for it.
func TestAPageThatGivesNoTokenIsReadWithTheGivenOne(t *testing.T) {
	each(t, func() *graph {
		g := answering(getPage, `{"id":"1001","name":"Example Bakery"}`)()
		g.token = userToken
		return g
	}, func(t *testing.T, executor integrations.Executor, g *graph) {
		report := check(t, executor, metaleads.SettingsVersion, credentials)
		require.Len(t, report.GetSubscriptionTopics(), 1)
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetSubscriptionTopics()[0].GetAvailability())
		assert.Equal(t, []string{getPage, getForms, getLeads}, g.calls())
	})
}

func TestWhatMetasCodesSay(t *testing.T) {
	const (
		throttled = v1.IssueKind_ISSUE_KIND_THROTTLED
		invalid   = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
		denied    = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
		setup     = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
		passing   = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
		odd       = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
	)
	for code, want := range map[int32]v1.IssueKind{
		4: throttled, 17: throttled, 32: throttled, 341: throttled, 613: throttled, 80000: throttled, 80099: throttled, 80100: odd,
		102: invalid, 190: invalid, 10: denied, 200: denied, 299: denied, 300: odd, 100: setup, 803: setup, 1: passing, 2: passing, 368: passing,
	} {
		t.Run(strconv.Itoa(int(code)), func(t *testing.T) {
			each(t, func() *graph { return &graph{refusals: map[string]string{getPage: strconv.Itoa(int(code))}} },
				func(t *testing.T, executor integrations.Executor, _ *graph) {
					issue := check(t, executor, metaleads.SettingsVersion, credentials).GetIssue()
					assert.Equal(t, want, issue.GetKind())
					assert.Equal(t, code, issue.GetErrorCode())
				})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool, settings map[string]string) v1.IssueKind {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: accountOf("1001"), TopicId: "leads", Url: address, Active: active, VerificationSettings: settings,
	})
	require.NoError(t, err)
	return reply.GetIssue().GetKind()
}

// challenge is Meta's check of the address with a token.
func challenge(mode, text, token string, settings map[string]string) *v1.VerifyCallbackRequest {
	query := url.Values{"hub.mode": {mode}, "hub.challenge": {text}, "hub.verify_token": {token}}
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: metaleads.SettingsVersion},
		Method:  http.MethodGet, Url: address + "?" + query.Encode(), Settings: settings,
	}
}

func TestSubscribingAnswersMetasOwnCheckOfTheAddress(t *testing.T) {
	const text = "1158201444"
	each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
		var token string
		var failed error
		replies := map[string]*v1.VerifyCallbackResponse{}
		g.onRegister = func(params url.Values) {
			token = params.Get("verify_token")
			for name, request := range map[string]*v1.VerifyCallbackRequest{
				"the token":    challenge("subscribe", text, token, verification),
				"a guess":      challenge("subscribe", text, "guess", verification),
				"another mode": challenge("unsubscribe", text, token, verification),
				"no challenge": challenge("subscribe", "", token, verification),
			} {
				reply, err := executor.VerifyCallback(t.Context(), request)
				replies[name], failed = reply, errors.Join(failed, err)
			}
		}
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_UNSPECIFIED, subscribe(t, executor, true, verification))
		require.Equal(t, []string{getHooks, getPage, addHook, install}, g.calls())
		require.NoError(t, failed)
		assert.Empty(t, cmp.Diff(map[string]*v1.VerifyCallbackResponse{
			"the token": {
				Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
				Result:  &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{Body: []byte(text), ContentType: "text/plain"}},
			},
			"a guess":      {Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
			"another mode": {Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
			"no challenge": {Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		}, replies, protocmp.Transform()))
		assert.NotEmpty(t, token)
		// The token is shown to whoever reads the app's webhooks, and the secret is not.
		assert.NotContains(t, token, appSecret)
		assert.Equal(t, url.Values{
			"object": {"page"}, "callback_url": {address}, "fields": {"leadgen"}, "include_values": {"true"}, "verify_token": {token},
		}, g.sent[2].params)
		assert.Equal(t, url.Values{"subscribed_fields": {"leadgen"}}, g.sent[3].params)
	})
}

func TestTheOneAddressOfAnApp(t *testing.T) {
	hooks := func(callback string) string {
		return dataOf(object{"object": "page", "callback_url": callback}, object{"object": "user", "callback_url": "https://example.com/user"})
	}
	const other = "https://example.com/other"
	for name, test := range map[string]struct {
		present  string
		active   bool
		refusals map[string]string
		issue    v1.IssueKind
		calls    []string
	}{
		"ours is registered again":            {hooks(address), true, nil, 0, []string{getHooks, getPage, addHook, install}},
		"another's is not replaced":           {hooks(other), true, nil, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, []string{getHooks}},
		"another's is not removed":            {hooks(other), false, nil, 0, []string{getHooks}},
		"ours is removed":                     {hooks(address), false, nil, 0, []string{getHooks, getPage, endHook, remove}},
		"none is there to remove":             {hooks(""), false, nil, 0, []string{getHooks, getPage, remove}},
		"ours is removed with an old token":   {hooks(address), false, map[string]string{getPage: "190"}, 0, []string{getHooks, getPage, endHook}},
		"a removal Meta refuses is not ended": {hooks(address), false, map[string]string{endHook: "4"}, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{getHooks, getPage, endHook}},
		"a wrong app secret":                  {hooks(address), true, map[string]string{getHooks: "190"}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{getHooks}},
		"an old token registers nothing":      {hooks(address), true, map[string]string{getPage: "190"}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{getHooks, getPage}},
		"a Page the token may not manage":     {hooks(address), true, map[string]string{install: "200"}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{getHooks, getPage, addHook, install}},
		"an answer without the addresses":     {`{}`, true, nil, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, []string{getHooks}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := answering(getHooks, test.present)()
				g.refusals = test.refusals
				return g
			}, func(t *testing.T, executor integrations.Executor, g *graph) {
				assert.Equal(t, test.issue, subscribe(t, executor, test.active, verification))
				assert.Equal(t, test.calls, g.calls())
				for _, request := range g.sent {
					// Without the object Meta would end every subscription of the app.
					if request.call == endHook {
						assert.Equal(t, url.Values{"object": {"page"}}, request.params)
					}
				}
			})
		})
	}
}

func TestAnAppWithoutAnIdOrASecretIsNotCalled(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		"an app that is no id": {"appId": "me", "appSecret": appSecret}, "no secret": {"appId": "2002"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
				assert.Equal(t, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, subscribe(t, executor, true, settings))
				assert.Empty(t, g.calls())
			})
		})
	}
}

func signature(key, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	return hex.EncodeToString(mac.Sum(nil))
}

// delivery is a notification signed with a key.
func delivery(key, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: metaleads.SettingsVersion}, Method: http.MethodPost, Url: address, Body: []byte(body),
		Settings: verification,
		Headers:  []*v1.CallbackHeader{{Name: "X-Hub-Signature-256", Values: [][]byte{[]byte("sha256=" + signature(key, body))}}},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	reply, err := executor.VerifyCallback(t.Context(), request)
	require.NoError(t, err)
	return reply
}

// change tells of a lead, whose id Meta writes as a number or as a string.
func change(lead any) object {
	return object{"field": "leadgen", "value": object{"leadgen_id": lead, "page_id": 1001, "form_id": 3003, "created_time": 1796119200}}
}

func batch(changes ...any) string {
	return jsontest.Of(object{"object": "page", "entry": list{object{"id": 1001, "time": 1796119200, "changes": append(list{}, changes...)}}})
}

func referenceOf(page, lead string) *v1.NotificationReference {
	return &v1.NotificationReference{Kind: "lead", Id: page + "/" + lead, DeliveryId: "lead:" + lead}
}

func TestEachLeadOfANotificationIsNamed(t *testing.T) {
	nameless := object{"field": "leadgen", "value": object{"page_id": 1001}}
	// most is as many leads as one delivery can name.
	most, mostNamed := list{}, []*v1.NotificationReference{}
	for i := range integrations.MaxNotificationReferences {
		most, mostNamed = append(most, change(i+1)), append(mostNamed, referenceOf("1001", strconv.Itoa(i+1)))
	}
	for name, test := range map[string]struct {
		body  string
		leads []*v1.NotificationReference
	}{
		"a batch": {batch(change(4004), change("4005"), change(4004)), []*v1.NotificationReference{referenceOf("1001", "4004"), referenceOf("1001", "4005")}},
		"an id past a float": {
			batch(change(json.Number("12345678901234567891"))), []*v1.NotificationReference{referenceOf("1001", "12345678901234567891")},
		},
		"one lead of two read":             {batch(nameless, change(4004)), []*v1.NotificationReference{referenceOf("1001", "4004")}},
		"as many as one delivery can name": {batch(most...), mostNamed},
		"a lead that names its Page is of that one": {
			jsontest.Edit(t, batch(change(4004)), jsontest.Replace("/entry/0/id", 1009)), []*v1.NotificationReference{referenceOf("1001", "4004")},
		},
		"a lead without its Page is of the entry's": {
			jsontest.Edit(t, batch(change(4004)), jsontest.Replace("/entry/0/id", 1009), jsontest.Remove("/entry/0/changes/0/value/page_id")),
			[]*v1.NotificationReference{referenceOf("1009", "4004")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			want := &v1.VerifyCallbackResponse{
				Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
				Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{NotificationReferences: test.leads}},
				Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
			}
			each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
				reply := send(t, executor, delivery(appSecret, test.body))
				assert.Empty(t, cmp.Diff(want, reply, protocmp.Transform()))
				for _, reference := range reply.GetBusinessEvents().GetNotificationReferences() {
					assert.True(t, integrations.ValidNotificationReference(reference), reference.GetId())
				}
				assert.Empty(t, g.calls())
			})
		})
	}
}

func TestANotificationThatNamesNoLead(t *testing.T) {
	unsupported, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	put := delivery(appSecret, batch(change(4004)))
	put.Method = http.MethodPut
	tooMany := list{}
	for i := range integrations.MaxNotificationReferences + 1 {
		tooMany = append(tooMany, change(i+1))
	}
	for name, test := range map[string]struct {
		request *v1.VerifyCallbackRequest
		outcome v1.CallbackOutcome
	}{
		"another field":         {delivery(appSecret, batch(object{"field": "feed", "value": object{"item": "post"}})), unsupported},
		"another object":        {delivery(appSecret, jsontest.Edit(t, batch(change(4004)), jsontest.Replace("/object", "user"))), unsupported},
		"a lead without its id": {delivery(appSecret, batch(object{"field": "leadgen", "value": object{"page_id": 1001}})), malformed},
		"a Page whose id is a path": {
			delivery(appSecret, jsontest.Edit(t, batch(change(4004)), jsontest.Replace("/entry/0/changes/0/value/page_id", "../1001"))), malformed,
		},
		"a lead whose id is a path":             {delivery(appSecret, batch(change("../4004"))), malformed},
		"more leads than one delivery can name": {delivery(appSecret, batch(tooMany...)), malformed},
		"not JSON":                              {delivery(appSecret, "lead"), malformed},
		"a PUT":                                 {put, malformed},
		"another secret":                        {delivery("guess", batch(change(4004))), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply := send(t, executor, test.request)
				assert.Equal(t, test.outcome, reply.GetOutcome())
				assert.Nil(t, reply.GetResult())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	// Anyone can sign with an empty key, and make of it the token of the address.
	requests := map[string]func() *v1.VerifyCallbackRequest{
		"a notification": func() *v1.VerifyCallbackRequest { return delivery("", batch(change(4004))) },
		"a check of the address": func() *v1.VerifyCallbackRequest {
			return challenge("subscribe", "1158201444", signature("", "sphericon lead webhook"), nil)
		},
	}
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"appId": "2002", "appSecret": ""}} {
		for what, request := range requests {
			t.Run(name+"/"+what, func(t *testing.T) {
				each(t, plain, func(t *testing.T, executor integrations.Executor, _ *graph) {
					forged := request()
					forged.Settings = settings
					reply := send(t, executor, forged)
					assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
					assert.Nil(t, reply.GetResult())
				})
			})
		}
	}
}

// resolve reads the lead of a genuine notification for the account of a Page.
func resolve(t *testing.T, executor integrations.Executor, page string) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	references := send(t, executor, delivery(appSecret, batch(change(4004)))).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: accountOf(page), Reference: references[0]})
}

// operations are the person and the event of the lead.
func operations(t *testing.T, executor integrations.Executor) (identify, track *v1.EventSourceResult) {
	t.Helper()
	reply, err := resolve(t, executor, "1001")
	require.NoError(t, err)
	assert.Nil(t, reply.GetIssue())
	items := reply.GetOperations().GetItems()
	require.Len(t, items, 2)
	return items[0], items[1]
}

func TestALeadIsAboutThePersonWhoAnswered(t *testing.T) {
	const id, email = "lead:4004", "ada@example.com"
	at := timestamppb.New(time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC))
	each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
		identify, track := operations(t, executor)
		assert.Empty(t, cmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
		}, identify, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceIdentify{}, "traits_json")))
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(),
			`{"email":"ada@example.com","firstName":"Ada","lastName":"King Lovelace","phone":"+442079460958"}`)
		// The box that is ticked from the start is no question.
		assert.Empty(t, cmp.Diff(&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Lead Form Submitted",
				ConsentSubmission: &v1.ConsentSubmission{FormId: "3003", FormName: "Spring form", Answers: []*v1.ConsentAnswer{
					{QuestionId: "news", Ticked: true, Wording: "Send me news by email", Brand: "Example Bakery"},
					{QuestionId: "terms", Ticked: true, Wording: "I accept the terms", Required: true, Brand: "Example Bakery"},
				}},
			}},
		}, track, protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), `{"leadId":"4004","formId":"3003","formName":"Spring form","adId":"5005","adName":"Cakes",
			"campaignId":"6006","campaignName":"Spring","platform":"ig","organic":false,"answers":{"cake":"Lemon, Plum"}}`)
		assert.Equal(t, []string{getPage, getLead, getForm}, g.calls())
	})
}

func TestWhichAnswersNameThePerson(t *testing.T) {
	answer := func(name, value string) jsontest.Change {
		return jsontest.Add("/field_data/-", object{"name": name, "values": list{value}})
	}
	workEmail, workPhone := answer("work_email", "ada@work.example.com"), answer("work_phone_number", "+1 650-555-0123")
	for name, test := range map[string]struct {
		changes []jsontest.Change
		want    object
	}{
		"a work email and phone beside the others": {
			[]jsontest.Change{workEmail, workPhone},
			object{"email": "ada@example.com", "firstName": "Ada", "lastName": "King Lovelace", "phone": "+442079460958"},
		},
		"a work email only": {
			[]jsontest.Change{workEmail, jsontest.Replace("/field_data/0/values", list{})},
			object{"email": "ada@work.example.com", "firstName": "Ada", "lastName": "King Lovelace", "phone": "+442079460958"},
		},
		"a work phone only": {
			[]jsontest.Change{workPhone, jsontest.Replace("/field_data/2/values", list{})},
			object{"email": "ada@example.com", "firstName": "Ada", "lastName": "King Lovelace", "phone": "+16505550123"},
		},
		"a first name beside the full one": {
			[]jsontest.Change{answer("first_name", "Augusta")},
			object{"email": "ada@example.com", "firstName": "Augusta", "phone": "+442079460958"},
		},
		"a last name beside the full one": {
			[]jsontest.Change{answer("last_name", "Byron")},
			object{"email": "ada@example.com", "lastName": "Byron", "phone": "+442079460958"},
		},
		"a full name of two words": {
			[]jsontest.Change{jsontest.Replace("/field_data/1/values", list{"Ada  Lovelace"})},
			object{"email": "ada@example.com", "firstName": "Ada", "lastName": "Lovelace", "phone": "+442079460958"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(getLead, jsontest.Edit(t, leadBody, test.changes...)), func(t *testing.T, executor integrations.Executor, _ *graph) {
				identify, track := operations(t, executor)
				jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), jsontest.Of(test.want))
				assert.Equal(t, test.want["email"], identify.GetEmail())
				assert.Equal(t, test.want["email"], track.GetEmail())
			})
		})
	}
}

func TestOnlyATickedBoxIsConsent(t *testing.T) {
	said := func(value any) list { return list{object{"checkbox_key": "news", "is_checked": value}} }
	for name, test := range map[string]struct {
		responses list
		ticked    bool
	}{
		"left empty":             {said(""), false},
		"not reported":           {list{}, false},
		"unticked, as a boolean": {said(false), false},
		"ticked, as a boolean":   {said(true), true},
		"ticked, as a number":    {said(1), true},
	} {
		t.Run(name, func(t *testing.T) {
			lead := jsontest.Edit(t, leadBody, jsontest.Replace("/custom_disclaimer_responses", test.responses))
			each(t, answering(getLead, lead), func(t *testing.T, executor integrations.Executor, _ *graph) {
				_, track := operations(t, executor)
				ticked := map[string]bool{}
				for _, answer := range track.GetTrack().GetConsentSubmission().GetAnswers() {
					ticked[answer.GetQuestionId()] = answer.GetTicked()
				}
				assert.Equal(t, map[string]bool{"news": test.ticked, "terms": false}, ticked)
			})
		})
	}
}

func TestAFormWithoutBoxesAsksForNoConsent(t *testing.T) {
	form := jsontest.Edit(t, formBody, jsontest.Remove("/legal_content"))
	each(t, answering(getForm, form), func(t *testing.T, executor integrations.Executor, _ *graph) {
		_, track := operations(t, executor)
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
	})
}

// The names of the answers tell who the person is when no form tells their types.
func TestALeadWithoutAFormIsReadWithoutIt(t *testing.T) {
	lead := jsontest.Edit(t, leadBody, jsontest.Remove("/form_id"), jsontest.Replace("/field_data/0/name", "email"), jsontest.Remove("/field_data/3"))
	each(t, answering(getLead, lead), func(t *testing.T, executor integrations.Executor, g *graph) {
		identify, track := operations(t, executor)
		assert.Equal(t, "ada@example.com", identify.GetEmail())
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), `{"leadId":"4004","adId":"5005","adName":"Cakes",
			"campaignId":"6006","campaignName":"Spring","platform":"ig","organic":false}`)
		assert.Nil(t, track.GetTrack().GetConsentSubmission())
		assert.Equal(t, []string{getPage, getLead}, g.calls())
	})
}

func TestALeadWithoutAccessToTheAdsIsReadWithoutThem(t *testing.T) {
	each(t, func() *graph { return &graph{adless: true} }, func(t *testing.T, executor integrations.Executor, g *graph) {
		_, track := operations(t, executor)
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), `{"leadId":"4004","formId":"3003","formName":"Spring form","answers":{"cake":"Lemon, Plum"}}`)
		assert.Equal(t, []string{getPage, getLead, getLead, getForm}, g.calls())
	})
}

func TestALeadThatCannotBeReadInFull(t *testing.T) {
	// A refusal that may be of the ads alone is asked about again without them.
	once, twice := []string{getPage, getLead}, []string{getPage, getLead, getLead}
	withForm := []string{getPage, getLead, getForm}
	refusedWith := func(call, refusal string) *graph { return &graph{refusals: map[string]string{call: refusal}} }
	for name, test := range map[string]struct {
		graph *graph
		page  string
		want  *v1.ResolveNotificationResponse
		calls []string
	}{
		"gone, or not loaded for now":   {refusedWith(getLead, "100"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 100), twice},
		"while the app is blocked":      {refusedWith(getLead, "403 368"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 368), once},
		"refused with an odd code":      {refusedWith(getLead, "403 9999"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 9999), once},
		"unauthorized with an odd code": {refusedWith(getLead, "401 9999"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 9999), once},
		"past the application limit":    {refusedWith(getLead, "341"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_THROTTLED, 341), once},
		"withheld": {refusedWith(getLead, "10"), "1001", &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
			Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED,
		}}, twice},
		"of another Page": {&graph{}, "1002", skippedAs("the lead is of another Page"), nil},
		"without an email": {
			answering(getLead, jsontest.Edit(t, leadBody, jsontest.Replace("/field_data/0/values", list{})))(), "1001",
			skippedAs("the lead has no email address"), withForm,
		},
		"of a form not loaded for now": {refusedWith(getForm, "100"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 100), withForm},
		"of a form withheld":           {refusedWith(getForm, "10"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, 10), withForm},
		// Without its questions the form would leave the lead no email address and no consent.
		"of a form that says nothing": {answering(getForm, `{}`)(), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0), withForm},
		"an expired token":            {refusedWith(getPage, "190"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 190), once[:1]},
		"a limit":                     {refusedWith(getLead, "80005"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_THROTTLED, 80005), once},
		"an outage":                   {refusedWith(getLead, "down"), "1001", retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0), once},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph { return &graph{answers: test.graph.answers, refusals: test.graph.refusals} },
				func(t *testing.T, executor integrations.Executor, g *graph) {
					reply, err := resolve(t, executor, test.page)
					require.NoError(t, err)
					assert.Empty(t, cmp.Diff(test.want, reply, protocmp.Transform()))
					assert.Equal(t, test.calls, g.calls())
				})
		})
	}
}

func skippedAs(reason string) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	}}}
}

// retriedFor tells that the lead was left to be read again, and why.
func retriedFor(issue v1.IssueKind, code int32) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: issue, ErrorCode: code}}
}

func TestABrokenAnswerIsAnError(t *testing.T) {
	for name, test := range map[string]struct {
		call, answer string
		calls        []string
	}{
		"another Page":          {getPage, jsontest.Edit(t, pageBody, jsontest.Replace("/id", "1002")), []string{getPage}},
		"a lead without a time": {getLead, jsontest.Edit(t, leadBody, jsontest.Remove("/created_time")), []string{getPage, getLead}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(test.call, test.answer), func(t *testing.T, executor integrations.Executor, g *graph) {
				_, err := resolve(t, executor, "1001")
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.calls, g.calls())
			})
		})
	}
}

func TestAReferenceTheAdapterDidNotMakeIsAnError(t *testing.T) {
	for name, reference := range map[string]*v1.NotificationReference{
		"another kind":        {Kind: "form", Id: "1001/4004", DeliveryId: "lead:4004"},
		"no Page":             {Kind: "lead", Id: "4004", DeliveryId: "lead:4004"},
		"a lead of more path": {Kind: "lead", Id: "1001/4004/leads", DeliveryId: "lead:4004"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, plain, func(t *testing.T, executor integrations.Executor, g *graph) {
				_, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{Account: accountOf("1001"), Reference: reference})
				require.ErrorContains(t, err, "failed")
				assert.Empty(t, g.calls())
			})
		})
	}
}

func listForms(t *testing.T, executor integrations.Executor) *v1.ListConsentFormsResponse {
	t.Helper()
	reply, err := executor.ListConsentForms(t.Context(), &v1.ListConsentFormsRequest{Account: accountOf("1001")})
	require.NoError(t, err)
	return reply
}

func TestTheFormsThatAskForConsent(t *testing.T) {
	// box is an optional checkbox that is empty from the start.
	box := func(key, text string) object {
		return object{"key": key, "text": text, "is_required": false, "is_checked_by_default": false}
	}
	spring := json.RawMessage(formBody)
	first := jsontest.Of(object{
		"data": list{
			spring, spring,
			object{"id": "3007", "name": "Unknown default", "status": "ACTIVE", "legal_content": asking(list{object{"key": "news", "text": "News", "is_required": false}})},
			object{"id": "3004", "name": "Old", "status": "ARCHIVED", "legal_content": asking(boxes)},
			object{"id": "3005", "name": "No boxes", "status": "ACTIVE"},
			object{"id": "../3008", "name": "An id that is a path", "status": "ACTIVE", "legal_content": asking(boxes)},
		},
		"paging": object{"next": "https://graph.facebook.com/next?access_token=private", "cursors": object{"after": "second"}},
	})
	second := jsontest.Of(object{
		"data": list{object{"id": "3006", "name": "", "status": "ACTIVE", "legal_content": asking(list{
			box("news", "News"), box(strings.Repeat("k", 257), "Long"), box("news", "The same key"), box("", "No key"), box("blank", " "),
		})}},
		"paging": object{"cursors": object{"after": "third"}},
	})
	want := &v1.ListConsentFormsResponse{Forms: []*v1.ConsentForm{
		{Id: "3003", DisplayName: "Spring form", Questions: []*v1.ConsentQuestion{
			{Id: "news", Wording: "Send me news by email"}, {Id: "terms", Wording: "I accept the terms", Required: true},
		}},
		{Id: "3006", DisplayName: "3006", Questions: []*v1.ConsentQuestion{{Id: "news", Wording: "News"}}},
	}}
	each(t, func() *graph {
		g := answering(getForms, first)()
		g.answers[getForms+"?after=second"] = second
		return g
	}, func(t *testing.T, executor integrations.Executor, g *graph) {
		assert.Empty(t, cmp.Diff(want, listForms(t, executor), protocmp.Transform()))
		require.Equal(t, []string{getPage, getForms, getForms}, g.calls())
		assert.Empty(t, g.sent[1].params.Get("after"))
		assert.Equal(t, "second", g.sent[2].params.Get("after"))
	})
}

func TestAListOfFormsIsCutAtItsBound(t *testing.T) {
	for name, test := range map[string]struct {
		count      int
		incomplete bool
	}{
		"at the bound": {integrations.MaxConsentForms, false}, "past the bound": {integrations.MaxConsentForms + 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			rows := list{}
			for i := range test.count {
				rows = append(rows, object{"id": strconv.Itoa(i + 1), "status": "ACTIVE", "legal_content": asking(boxes)})
			}
			each(t, answering(getForms, dataOf(rows...)), func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply := listForms(t, executor)
				assert.Nil(t, reply.GetIssue())
				assert.Len(t, reply.GetForms(), integrations.MaxConsentForms)
				assert.Equal(t, test.incomplete, reply.GetIncomplete())
			})
		})
	}
}

func TestTheQuestionsOfAFormAreCutAtTheirBound(t *testing.T) {
	checkboxes := list{}
	for i := range integrations.MaxConsentQuestions + 1 {
		checkboxes = append(checkboxes, object{"key": strconv.Itoa(i), "text": "News", "is_checked_by_default": false})
	}
	each(t, answering(getForms, dataOf(object{"id": "3003", "status": "ACTIVE", "legal_content": asking(checkboxes)})),
		func(t *testing.T, executor integrations.Executor, _ *graph) {
			forms := listForms(t, executor).GetForms()
			require.Len(t, forms, 1)
			assert.Len(t, forms[0].GetQuestions(), integrations.MaxConsentQuestions)
		})
}

// Only the cursor leads to the next page, so a link without one is not followed.
func TestALinkWithoutACursorEndsTheForms(t *testing.T) {
	page := jsontest.Of(object{"data": list{json.RawMessage(formBody)}, "paging": object{"next": "https://graph.facebook.com/next?access_token=private"}})
	each(t, answering(getForms, page), func(t *testing.T, executor integrations.Executor, g *graph) {
		reply := listForms(t, executor)
		assert.Len(t, reply.GetForms(), 1)
		assert.False(t, reply.GetIncomplete())
		assert.Equal(t, []string{getPage, getForms}, g.calls())
	})
}

func TestFormsThatCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		call, refusal string
		want          v1.IssueKind
		calls         []string
	}{
		"no access to forms": {getForms, "200", v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{getPage, getForms}},
		"an expired token":   {getPage, "190", v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{getPage}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph { return &graph{refusals: map[string]string{test.call: test.refusal}} },
				func(t *testing.T, executor integrations.Executor, g *graph) {
					reply := listForms(t, executor)
					assert.Equal(t, test.want, reply.GetIssue().GetKind())
					assert.Empty(t, reply.GetForms())
					assert.Equal(t, test.calls, g.calls())
				})
		})
	}
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(metaleads.New(&http.Client{Transport: &graph{answers: answers()}})))
	integrationstest.SettingsVersions(t, registry, metaleads.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report := check(t, executor, version, example.Account)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, "1001", report.GetAccountId())
		})
}

func TestAnAnswerWithoutTheFormsIsNotAnEmptyList(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want v1.IssueKind
	}{
		"empty":   {`{"data":[]}`, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"missing": {`{"paging":{}}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"null":    {`{"data":null}`, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, answering(getForms, test.body), func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply := listForms(t, executor)
				assert.Equal(t, test.want, reply.GetIssue().GetKind())
				assert.Empty(t, reply.GetForms())
				assert.False(t, reply.GetIncomplete())
			})
		})
	}
}

func TestACancelledContextIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := metaleads.New(nil).Callbacks.VerifyCallback(ctx, &v1.VerifyCallbackRequest{})
	assert.ErrorIs(t, err, context.Canceled)
}
