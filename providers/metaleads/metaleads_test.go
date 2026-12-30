package metaleads_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/metaleads"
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

type sent struct {
	call   string
	params url.Values
}

// graph answers "METHOD /path" and refuses a call made with another token than Meta would take.
type graph struct {
	answers map[string]string
	// refusals are the error codes of a call, with a 403 when "403 " goes before the code, or "down".
	refusals map[string]string
	sent     []sent
	// onRegister runs while Meta handles the registration of an address.
	onRegister func(params url.Values)
	// adless refuses the fields of the ad, as a token without access to the ads is.
	adless bool
}

func (g *graph) RoundTrip(req *http.Request) (*http.Response, error) {
	path, versioned := strings.CutPrefix(req.URL.Path, "/v27.0")
	call := req.Method + " " + path
	want := pageToken
	if token, ok := tokens[call]; ok {
		want = token
	}
	if req.URL.Host != "graph.facebook.com" || !versioned || req.Header.Get("Authorization") != "Bearer "+want {
		return nil, fmt.Errorf("unexpected host, version or token for %s", call)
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
		code, forbidden := strings.CutPrefix(refusal, "403 ")
		status, answer = http.StatusBadRequest, fmt.Sprintf(`{"error":{"message":"private","code":%s}}`, code)
		if forbidden {
			status = http.StatusForbidden
		}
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
	if object, ok := body.(map[string]any); ok && object["data"] != nil {
		object["data"] = prune(object["data"], tree)
	} else {
		body = prune(body, tree)
	}
	kept, _ := json.Marshal(body)
	return string(kept)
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
	case []any:
		for i := range value {
			value[i] = prune(value[i], fields)
		}
	case map[string]any:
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
	calls := make([]string, len(g.sent))
	for i, request := range g.sent {
		calls[i] = request.call
	}
	return calls
}

const (
	pageBody = `{"id":"1001","name":"Example Bakery","access_token":"` + pageToken + `"}`
	boxes    = `[{"key":"news","text":"Send me news by email","is_required":false,"is_checked_by_default":false},
		{"key":"terms","text":"I accept the terms","is_checked_by_default":false},
		{"key":"offers","text":"Send me offers","is_required":false,"is_checked_by_default":true}]`
	formBody = `{"id":"3003","name":"Spring form","status":"ACTIVE",
		"questions":[{"key":"your_email","type":"EMAIL"},{"key":"full_name","type":"FULL_NAME"},{"key":"phone_number","type":"PHONE"},{"key":"cake","type":"CUSTOM"}],
		"legal_content":{"custom_disclaimer":{"checkboxes":` + boxes + `}}}`
	leadBody = `{"id":"4004","created_time":"2026-12-01T10:00:00+0000","form_id":"3003",
		"ad_id":"5005","ad_name":"Cakes","campaign_id":"6006","campaign_name":"Spring","platform":"ig","is_organic":false,
		"field_data":[{"name":"your_email","values":["ada@example.com"]},{"name":"full_name","values":["Ada King Lovelace"]},
			{"name":"phone_number","values":["+44 20 7946 0958"]},{"name":"cake","values":["Lemon","Plum"]},{"name":"empty","values":[]}],
		"custom_disclaimer_responses":[{"checkbox_key":"news","is_checked":"1"},{"checkbox_key":"terms","is_checked":"1"},{"checkbox_key":"offers","is_checked":"1"}]}`
)

func answers() map[string]string {
	return map[string]string{
		getPage: pageBody, getForm: formBody, getLead: leadBody, getLeads: `{"data":[{"id":"4004"}]}`,
		getForms: `{"data":[` + formBody + `]}`, getHooks: `{"data":[]}`,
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
			if err := registry.Register(metaleads.New(&http.Client{Transport: g})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, g)
		})
	}
}

func TestTheCheckTellsWhetherLeadsCanBeRead(t *testing.T) {
	available, unavailable, unknown := v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		refusals      map[string]string
		access, leads v1.CheckState
		issue         v1.IssueKind
	}{
		"all is allowed":       {nil, available, available, v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"an expired token":     {map[string]string{getPage: "190"}, unavailable, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"an unknown Page":      {map[string]string{getPage: "100"}, unavailable, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a limit of the Page":  {map[string]string{getPage: "80001"}, unknown, 0, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"an outage":            {map[string]string{getPage: "down"}, unknown, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"no access to forms":   {map[string]string{getForms: "200"}, available, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"no access to leads":   {map[string]string{getLeads: "10"}, available, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"a limit of the leads": {map[string]string{getLeads: "80005"}, available, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph { return &graph{refusals: test.refusals} }, func(t *testing.T, executor integrations.Executor, _ *graph) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1, Access: integrations.ByCredentials(credentials)},
				})
				if err != nil || report.GetAccess() != test.access {
					t.Fatalf("report = %v, %v", report, err)
				}
				if test.access != available {
					if report.GetIssue().GetKind() != test.issue {
						t.Errorf("issue = %v", report.GetIssue().GetKind())
					}
					return
				}
				leads := report.GetSubscriptionTopics()[0]
				if report.GetAccountId() != "1001" || leads.GetId() != "leads" || leads.GetAvailability() != test.leads || leads.GetIssue().GetKind() != test.issue {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func subscribe(t *testing.T, executor integrations.Executor, active bool) v1.IssueKind {
	t.Helper()
	reply, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1, Id: "1001", Access: integrations.ByCredentials(credentials)}, TopicId: "leads", Url: address, Active: active,
		VerificationSettings: verification,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply.GetIssue().GetKind()
}

func TestSubscribingAnswersMetasOwnCheckOfTheAddress(t *testing.T) {
	var executor integrations.Executor
	open := func() *graph {
		g := &graph{}
		g.onRegister = func(params url.Values) {
			if params.Get("callback_url") != address || params.Get("object") != "page" || params.Get("fields") != "leadgen" {
				t.Errorf("registered %v", params)
			}
			for token, want := range map[string]v1.CallbackOutcome{
				params.Get("verify_token"): v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
				"guess":                    v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC,
			} {
				query := url.Values{"hub.mode": {"subscribe"}, "hub.challenge": {"1158201444"}, "hub.verify_token": {token}}
				reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1}, Method: http.MethodGet, Url: address + "?" + query.Encode(), Settings: verification,
				})
				if err != nil || reply.GetOutcome() != want {
					t.Errorf("challenge: %v, %v", reply, err)
				}
				if want == v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED && string(reply.GetChallenge().GetBody()) != "1158201444" {
					t.Errorf("answered %q", reply.GetChallenge().GetBody())
				}
			}
		}
		return g
	}
	each(t, open, func(t *testing.T, running integrations.Executor, g *graph) {
		executor = running
		if issue := subscribe(t, executor, true); issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			t.Fatalf("issue = %v", issue)
		}
		if calls := g.calls(); !slices.Equal(calls, []string{getHooks, getPage, addHook, install}) {
			t.Errorf("calls = %v", calls)
		}
		if fields := g.sent[3].params.Get("subscribed_fields"); fields != "leadgen" {
			t.Errorf("the Page sends %q", fields)
		}
	})
}

func TestTheOneAddressOfAnApp(t *testing.T) {
	hooks := func(callback string) string {
		return fmt.Sprintf(`{"data":[{"object":"user","callback_url":"https://example.com/user"},{"object":"page","callback_url":%q}]}`, callback)
	}
	for name, test := range map[string]struct {
		present  string
		active   bool
		refusals map[string]string
		issue    v1.IssueKind
		calls    []string
	}{
		"ours is registered again":            {address, true, nil, 0, []string{getHooks, getPage, addHook, install}},
		"another's is not replaced":           {"https://example.com/other", true, nil, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, []string{getHooks}},
		"another's is not removed":            {"https://example.com/other", false, nil, 0, []string{getHooks}},
		"ours is removed":                     {address, false, nil, 0, []string{getHooks, getPage, endHook, remove}},
		"ours is removed with an old token":   {address, false, map[string]string{getPage: "190"}, 0, []string{getHooks, getPage, endHook}},
		"a removal Meta refuses is not ended": {address, false, map[string]string{endHook: "4"}, v1.IssueKind_ISSUE_KIND_THROTTLED, []string{getHooks, getPage, endHook}},
		"a wrong app secret":                  {address, true, map[string]string{getHooks: "190"}, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, []string{getHooks}},
		"a Page the token may not manage":     {address, true, map[string]string{install: "200"}, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, []string{getHooks, getPage, addHook, install}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := &graph{answers: answers(), refusals: test.refusals}
				g.answers[getHooks] = hooks(test.present)
				return g
			}, func(t *testing.T, executor integrations.Executor, g *graph) {
				if issue := subscribe(t, executor, test.active); issue != test.issue {
					t.Errorf("issue = %v", issue)
				}
				if calls := g.calls(); !slices.Equal(calls, test.calls) {
					t.Errorf("calls = %v", calls)
				}
				for _, request := range g.sent {
					// Without the object Meta would end every subscription of the app.
					if request.call == endHook && request.params.Get("object") != "page" {
						t.Errorf("removed %v", request.params)
					}
				}
			})
		})
	}
}

func deliver(t *testing.T, executor integrations.Executor, secret, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	reply, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address, Body: []byte(body), Settings: verification,
		Headers: []*v1.CallbackHeader{{Name: "X-Hub-Signature-256", Values: [][]byte{[]byte("sha256=" + hex.EncodeToString(mac.Sum(nil)))}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func change(lead string) string {
	return `{"field":"leadgen","value":{"leadgen_id":` + lead + `,"page_id":1001,"form_id":3003,"created_time":1796119200}}`
}

func batch(changes ...string) string {
	return `{"object":"page","entry":[{"id":1001,"time":1796119200,"changes":[` + strings.Join(changes, ",") + `]}]}`
}

func TestEachLeadOfANotificationIsNamed(t *testing.T) {
	verified, unsupported, malformed := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	for name, test := range map[string]struct {
		secret, body string
		outcome      v1.CallbackOutcome
		leads        []string
	}{
		"a batch":               {appSecret, batch(change("4004"), change(`"4005"`), change("4004")), verified, []string{"lead:4004", "lead:4005"}},
		"an id past a float":    {appSecret, batch(change("12345678901234567891")), verified, []string{"lead:12345678901234567891"}},
		"another field":         {appSecret, batch(`{"field":"feed","value":{"item":"post"}}`), unsupported, nil},
		"another object":        {appSecret, strings.Replace(batch(change("4004")), `"page"`, `"user"`, 1), unsupported, nil},
		"a lead without its id": {appSecret, batch(`{"field":"leadgen","value":{"page_id":1001}}`), malformed, nil},
		"one lead of two read":  {appSecret, batch(`{"field":"leadgen","value":{"page_id":1001}}`, change("4004")), verified, []string{"lead:4004"}},
		"not JSON":              {appSecret, "lead", malformed, nil},
		"another secret":        {"guess", batch(change("4004")), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph { return &graph{} }, func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply := deliver(t, executor, test.secret, test.body)
				var leads []string
				for _, reference := range reply.GetBusinessEvents().GetNotificationReferences() {
					if !integrations.ValidNotificationReference(reference) {
						t.Errorf("reference = %v", reference)
					}
					leads = append(leads, reference.GetDeliveryId())
				}
				if reply.GetOutcome() != test.outcome || !slices.Equal(leads, test.leads) {
					t.Errorf("reply = %v", reply)
				}
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, account string) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	reference := deliver(t, executor, appSecret, batch(change("4004"))).GetBusinessEvents().GetNotificationReferences()[0]
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
}

func TestALeadIsAboutThePersonWhoAnswered(t *testing.T) {
	each(t, func() *graph { return &graph{} }, func(t *testing.T, executor integrations.Executor, _ *graph) {
		reply, err := resolve(t, executor, "1001")
		items := reply.GetOperations().GetItems()
		if err != nil || len(items) != 2 {
			t.Fatalf("reply = %v, %v", reply, err)
		}
		at := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
		for _, item := range items {
			if item.GetMessageId() != "lead:4004" || item.GetEmail() != "ada@example.com" || item.GetUserId() != "" || !item.GetOccurredAt().AsTime().Equal(at) {
				t.Errorf("operation = %v", item)
			}
		}
		same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada","lastName":"King Lovelace","phone":"+442079460958"}`)
		track := items[1].GetTrack()
		if track.GetAction() != "Lead Form Submitted" {
			t.Errorf("action = %q", track.GetAction())
		}
		same(t, track.GetPropertiesJson(), `{"leadId":"4004","formId":"3003","formName":"Spring form","adId":"5005","adName":"Cakes",
			"campaignId":"6006","campaignName":"Spring","platform":"ig","organic":false,"answers":{"cake":"Lemon, Plum"}}`)
		submission := track.GetConsentSubmission()
		if submission.GetFormId() != "3003" || submission.GetFormName() != "Spring form" || len(submission.GetAnswers()) != 2 {
			t.Fatalf("submission = %v", submission)
		}
		news, terms := submission.GetAnswers()[0], submission.GetAnswers()[1]
		if news.GetQuestionId() != "news" || !news.GetTicked() || news.GetRequired() || news.GetWording() != "Send me news by email" || news.GetBrand() != "Example Bakery" {
			t.Errorf("news = %v", news)
		}
		if terms.GetQuestionId() != "terms" || !terms.GetRequired() {
			t.Errorf("terms = %v", terms)
		}
	})
}

func same(t *testing.T, got []byte, want string) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestAWorkEmailNamesThePersonWhenThereIsNoOther(t *testing.T) {
	both := strings.Replace(leadBody, `{"name":"cake"`, `{"name":"work_email","values":["ada@work.example.com"]},{"name":"cake"`, 1)
	for name, test := range map[string]struct{ lead, email string }{
		"both":      {both, "ada@example.com"},
		"work only": {strings.Replace(both, `"ada@example.com"`, "", 1), "ada@work.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := &graph{answers: answers()}
				g.answers[getLead] = test.lead
				return g
			}, func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply, err := resolve(t, executor, "1001")
				if items := reply.GetOperations().GetItems(); err != nil || len(items) != 2 || items[0].GetEmail() != test.email {
					t.Errorf("reply = %v, %v", reply, err)
				}
			})
		})
	}
}

func TestAnUntickedBoxIsNoConsent(t *testing.T) {
	for name, responses := range map[string]string{
		"left empty": `[{"checkbox_key":"news","is_checked":""}]`, "not reported": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := &graph{answers: answers()}
				g.answers[getLead] = leadBody[:strings.Index(leadBody, `"custom_disclaimer_responses"`)] + `"custom_disclaimer_responses":` + responses + `}`
				return g
			}, func(t *testing.T, executor integrations.Executor, _ *graph) {
				reply, err := resolve(t, executor, "1001")
				if err != nil || len(reply.GetOperations().GetItems()) != 2 {
					t.Fatalf("reply = %v, %v", reply, err)
				}
				for _, answer := range reply.GetOperations().GetItems()[1].GetTrack().GetConsentSubmission().GetAnswers() {
					if answer.GetTicked() {
						t.Errorf("answer = %v", answer)
					}
				}
			})
		})
	}
}

func TestALeadThatCannotBeReadInFull(t *testing.T) {
	for name, test := range map[string]struct {
		account  string
		refusals map[string]string
		adless   bool
		lead     string
		check    func(t *testing.T, reply *v1.ResolveNotificationResponse, err error)
	}{
		"gone, or not loaded for now": {refusals: map[string]string{getLead: "100"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)},
		"while the app is blocked":    {refusals: map[string]string{getLead: "403 368"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"refused with an odd code":    {refusals: map[string]string{getLead: "403 9999"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"past the application limit":  {refusals: map[string]string{getLead: "341"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"withheld": {refusals: map[string]string{getLead: "10"}, check: func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			if err != nil || reply.GetIgnored() != v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED {
				t.Errorf("reply = %v, %v", reply, err)
			}
		}},
		"of another Page": {account: "1002", check: skippedAs("the lead is of another Page")},
		"without an email": {lead: `{"id":"4004","created_time":"2026-12-01T10:00:00+0000","form_id":"3003","field_data":[{"name":"phone_number","values":["+442079460958"]}]}`,
			check: skippedAs("the lead has no email address")},
		"without access to the ads": {adless: true, check: func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
			items := reply.GetOperations().GetItems()
			if err != nil || len(items) != 2 {
				t.Fatalf("reply = %v, %v", reply, err)
			}
			same(t, items[1].GetTrack().GetPropertiesJson(), `{"leadId":"4004","formId":"3003","formName":"Spring form","answers":{"cake":"Lemon, Plum"}}`)
		}},
		"of a form not loaded for now": {refusals: map[string]string{getForm: "100"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)},
		"of a form withheld":           {refusals: map[string]string{getForm: "10"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)},
		"an expired token":             {refusals: map[string]string{getPage: "190"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"a limit":                      {refusals: map[string]string{getLead: "80005"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"an outage":                    {refusals: map[string]string{getLead: "down"}, check: retriedFor(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *graph {
				g := &graph{answers: answers(), refusals: test.refusals, adless: test.adless}
				if test.lead != "" {
					g.answers[getLead] = test.lead
				}
				return g
			}, func(t *testing.T, executor integrations.Executor, _ *graph) {
				account := test.account
				if account == "" {
					account = "1001"
				}
				reply, err := resolve(t, executor, account)
				test.check(t, reply, err)
			})
		})
	}
}

func skippedAs(reason string) func(*testing.T, *v1.ResolveNotificationResponse, error) {
	return func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
		t.Helper()
		items := reply.GetOperations().GetItems()
		if err != nil || len(items) != 1 || items[0].GetIgnore().GetReason() != reason {
			t.Errorf("reply = %v, %v", reply, err)
		}
	}
}

// retriedFor tells that the lead was left to be read again, and why.
func retriedFor(issue v1.IssueKind) func(*testing.T, *v1.ResolveNotificationResponse, error) {
	return func(t *testing.T, reply *v1.ResolveNotificationResponse, err error) {
		t.Helper()
		if err != nil || reply.GetIssue().GetKind() != issue || reply.GetResult() != nil {
			t.Errorf("reply = %v, %v", reply, err)
		}
	}
}

func listForms(t *testing.T, executor integrations.Executor) *v1.ListConsentFormsResponse {
	t.Helper()
	reply, err := executor.ListConsentForms(t.Context(), &v1.ListConsentFormsRequest{
		Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: 1, Id: "1001", Access: integrations.ByCredentials(credentials)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestTheFormsThatAskForConsent(t *testing.T) {
	each(t, func() *graph {
		g := &graph{answers: answers()}
		g.answers[getForms] = `{"data":[` + formBody + `,` + formBody + `,{"id":"3007","name":"Unknown default","status":"ACTIVE","legal_content":{"custom_disclaimer":{"checkboxes":[{"key":"news","text":"News","is_required":false}]}}},
			{"id":"3004","name":"Old","status":"ARCHIVED","legal_content":{"custom_disclaimer":{"checkboxes":` + boxes + `}}},
			{"id":"3005","name":"No boxes","status":"ACTIVE"}],"paging":{"next":"https://graph.facebook.com/next?access_token=private","cursors":{"after":"second"}}}`
		g.answers[getForms+"?after=second"] = `{"data":[{"id":"3006","name":"","status":"ACTIVE","legal_content":{"custom_disclaimer":{"checkboxes":[{"key":"news","text":"News","is_required":false,"is_checked_by_default":false},{"key":"` + strings.Repeat("k", 257) + `","text":"Long","is_checked_by_default":false}]}}}],"paging":{"cursors":{"after":"third"}}}`
		return g
	}, func(t *testing.T, executor integrations.Executor, g *graph) {
		reply := listForms(t, executor)
		forms := reply.GetForms()
		if reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED || len(forms) != 2 || forms[0].GetDisplayName() != "Spring form" || forms[1].GetDisplayName() != "3006" {
			t.Fatalf("forms = %v", reply)
		}
		if reply.GetIncomplete() {
			t.Error("the whole list is called incomplete")
		}
		questions := forms[0].GetQuestions()
		if len(questions) != 2 || questions[0].GetId() != "news" || questions[0].GetRequired() || questions[1].GetId() != "terms" || !questions[1].GetRequired() {
			t.Errorf("questions = %v", questions)
		}
		if calls := g.calls(); !slices.Equal(calls, []string{getPage, getForms, getForms}) {
			t.Errorf("calls = %v", calls)
		}
	})
}

func TestFormsThatCannotBeRead(t *testing.T) {
	each(t, func() *graph { return &graph{refusals: map[string]string{getForms: "200"}} }, func(t *testing.T, executor integrations.Executor, _ *graph) {
		if reply := listForms(t, executor); reply.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED || len(reply.GetForms()) != 0 {
			t.Errorf("reply = %v", reply)
		}
	})
}

func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(metaleads.New(&http.Client{Transport: &graph{answers: answers()}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, metaleads.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: metaleads.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != "1001" {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAnAnswerWithoutTheFormsIsNotAnEmptyList(t *testing.T) {
	for body, read := range map[string]bool{`{"data":[]}`: true, `{"paging":{}}`: false} {
		each(t, func() *graph {
			g := &graph{answers: answers()}
			g.answers[getForms] = body
			return g
		}, func(t *testing.T, executor integrations.Executor, _ *graph) {
			if reply := listForms(t, executor); (reply.GetIssue() == nil) != read || len(reply.GetForms()) != 0 {
				t.Errorf("%s: reply = %v", body, reply)
			}
		})
	}
}
