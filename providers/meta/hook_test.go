package meta_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	ingestURL   = "https://example.com/in/new-key"
	previousURL = "https://example.com/in/old-key"
	endpointURL = "https://example.com/connections/meta"
	foreignURL  = "https://other.example.com/whatsapp"
	hookSecret  = "secret-ingest-verify-token"
	appToken    = appID + "|" + appSecret
)

const (
	register = v1.HookAction_HOOK_ACTION_REGISTER
	release  = v1.HookAction_HOOK_ACTION_RELEASE
)

// metaState is the callback configuration Meta keeps for one number and its app.
type metaState struct {
	// number and account are the alternate callbacks of the number and its Messaging account.
	number, account string
	// app is the app's subscription to WhatsApp, none while its callback is empty.
	app      string
	fields   []string
	inactive bool
	// refuse answers a request, by its method and last path segment, with Meta's error.
	refuse map[string]refusal
}

// metaHooks is a fake Meta holding that configuration.
type metaHooks struct {
	t  *testing.T
	mu sync.Mutex
	metaState
	writes []string
}

type refusal struct{ status, code int }

func (m *metaHooks) reset(state metaState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metaState, m.writes = state, nil
}

// wrote lists the writes Meta took or refused, in order.
func (m *metaHooks) wrote() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.writes, "; ")
}

func (m *metaHooks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, edge, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v27.0/"), "/")
	want := token
	if edge == "subscriptions" {
		want = appToken
	}
	if r.Header.Get("Authorization") != "Bearer "+want {
		m.t.Errorf("%s %s: wrong token %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
	}
	kind := edge
	if kind == "" {
		kind = "number"
	}
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet {
		m.writes = append(m.writes, m.write(r, kind, body))
	}
	if refused, ok := m.refuse[r.Method+" "+kind]; ok {
		w.WriteHeader(refused.status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"secret text of Meta's"}}`, refused.code)
		return
	}
	switch {
	case r.Method == http.MethodGet && id == numberID && edge == "":
		if r.URL.Query().Get("fields") != "webhook_configuration" {
			m.t.Errorf("unexpected fields %q", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": numberID, "webhook_configuration": map[string]string{
			"phone_number": m.number, "whatsapp_business_account": m.account, "application": m.app,
		}})
		return
	case r.Method == http.MethodGet && id == appID && edge == "subscriptions":
		data := []map[string]any{{"object": "page", "callback_url": foreignURL, "active": true, "fields": []any{"feed"}}}
		if m.app != "" {
			fields := []any{}
			for _, field := range m.fields {
				fields = append(fields, map[string]string{"name": field, "version": "v27.0"})
			}
			data = append(data, map[string]any{"object": "whatsapp_business_account", "callback_url": m.app, "active": !m.inactive, "fields": fields})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	case r.Method == http.MethodPost && id == numberID && edge == "":
		var write struct {
			Configuration struct {
				URL string `json:"override_callback_uri"`
			} `json:"webhook_configuration"`
		}
		if json.Unmarshal(body, &write) != nil {
			m.t.Errorf("unreadable number write %q", body)
		}
		m.number = write.Configuration.URL
	case r.Method == http.MethodPost && id == messagingAccountID && edge == "subscribed_apps":
		m.account = ""
	case r.Method == http.MethodPost && id == appID && edge == "subscriptions":
		form, _ := url.ParseQuery(string(body))
		m.app, m.fields, m.inactive = form.Get("callback_url"), strings.Split(form.Get("fields"), ","), false
	case r.Method == http.MethodDelete && id == appID && edge == "subscriptions":
		m.app, m.fields = "", nil
	default:
		m.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = io.WriteString(w, `{"success":true}`)
}

func (m *metaHooks) write(r *http.Request, kind string, body []byte) string {
	switch {
	case kind == "number":
		var write struct {
			Configuration struct {
				URL   string `json:"override_callback_uri"`
				Token string `json:"verify_token"`
			} `json:"webhook_configuration"`
		}
		_ = json.Unmarshal(body, &write)
		return strings.TrimSpace("number " + write.Configuration.URL + " " + write.Configuration.Token)
	case kind == "subscribed_apps":
		return "subscribe account"
	case r.Method == http.MethodDelete:
		return "unsubscribe " + r.URL.Query().Get("object")
	default:
		form, _ := url.ParseQuery(string(body))
		return strings.Join([]string{"app", form.Get("object"), form.Get("callback_url"), form.Get("verify_token"), form.Get("fields")}, " ")
	}
}

// hooks runs a case embedded and through the gRPC executor, each against Meta in the given state.
func hooks(t *testing.T, state metaState, run func(t *testing.T, executor integrations.Executor, fake *metaHooks)) {
	t.Helper()
	fake := &metaHooks{t: t}
	each(t, fake, func(t *testing.T, executor integrations.Executor) {
		fake.reset(state)
		run(t, executor, fake)
	})
}

// inspect reads the number's address with the sender's settings, the app's without them.
func inspect(t *testing.T, executor integrations.Executor, use map[string]string) *v1.InspectHookResponse {
	t.Helper()
	response, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{
		Account: &v1.Account{ProviderId: "meta", SettingsVersion: 2, Access: integrations.ByCredentials(credentials)}, Settings: use,
	})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	noSecrets(t, response.String())
	return response
}

func configure(t *testing.T, executor integrations.Executor, request *v1.ConfigureHookRequest) *v1.ConfigureHookResponse {
	t.Helper()
	response, err := executor.ConfigureHook(t.Context(), request)
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	noSecrets(t, response.String())
	return response
}

func noSecrets(t *testing.T, reply string) {
	t.Helper()
	if strings.Contains(reply, "secret") {
		t.Fatalf("a credential or Meta's text reached the reply %v", reply)
	}
}

func account(credentials map[string]string) *v1.Account {
	return &v1.Account{ProviderId: "meta", SettingsVersion: 2, Access: integrations.ByCredentials(credentials)}
}

// number is a registration or release of the Integration's Ingest hook.
func number(action v1.HookAction, hook, previous string) *v1.ConfigureHookRequest {
	return &v1.ConfigureHookRequest{
		Account: account(credentials), Settings: settings, Action: action, Url: hook, PreviousUrl: previous, Secret: hookSecret,
	}
}

// app is a registration or release of the Connection's endpoint.
func app(action v1.HookAction, hook, previous string) *v1.ConfigureHookRequest {
	return &v1.ConfigureHookRequest{Account: account(credentials), Action: action, Url: hook, PreviousUrl: previous}
}

var (
	registered = &v1.ConfigureHookResponse{Registered: true}
	released   = &v1.ConfigureHookResponse{}
	held       = &v1.ConfigureHookResponse{HeldElsewhere: true}
)

func wantReply[T proto.Message](t *testing.T, got, want T) {
	t.Helper()
	if !proto.Equal(got, want) {
		t.Errorf("want reply {%v}, got {%v}", want, got)
	}
}

func wantWrites(t *testing.T, fake *metaHooks, want ...string) {
	t.Helper()
	if got := fake.wrote(); got != strings.Join(want, "; ") {
		t.Errorf("want writes %q, got %q", strings.Join(want, "; "), got)
	}
}

const (
	setNumber = "number " + ingestURL + " " + hookSecret
	subscribe = "subscribe account"
	setApp    = "app whatsapp_business_account " + endpointURL + " " + verify + " "
)

var bothFields = []string{"messages", "user_preferences"}

func TestInspectsTheNumbersAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		state metaState
		want  *v1.InspectHookResponse
	}{
		"free": {metaState{}, &v1.InspectHookResponse{}},
		// The app's address does not hold the number's: the number's own comes first.
		"app set":                    {metaState{app: foreignURL}, &v1.InspectHookResponse{}},
		"set":                        {metaState{number: ingestURL}, &v1.InspectHookResponse{Url: ingestURL}},
		"foreign":                    {metaState{number: foreignURL}, &v1.InspectHookResponse{Url: foreignURL}},
		"messaging account's":        {metaState{account: foreignURL}, &v1.InspectHookResponse{HeldElsewhere: true}},
		"overrides messaging accnt.": {metaState{number: ingestURL, account: foreignURL}, &v1.InspectHookResponse{Url: ingestURL}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, tc.state, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				wantReply(t, inspect(t, executor, settings), tc.want)
				wantWrites(t, fake)
			})
		})
	}
}

func TestSetsTheNumbersAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		state   metaState
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		writes  []string
	}{
		"free":                      {metaState{}, number(register, ingestURL, ""), registered, []string{subscribe, setNumber}},
		"matching":                  {metaState{number: ingestURL}, number(register, ingestURL, ""), registered, nil},
		"foreign":                   {metaState{number: foreignURL}, number(register, ingestURL, ""), held, nil},
		"rotation":                  {metaState{number: previousURL}, number(register, ingestURL, previousURL), registered, []string{subscribe, setNumber}},
		"rotation of a foreign one": {metaState{number: foreignURL}, number(register, ingestURL, previousURL), held, nil},
		// Subscribing the app would remove the Messaging account's address.
		"messaging account held":                      {metaState{account: foreignURL}, number(register, ingestURL, ""), held, nil},
		"messaging account is ours":                   {metaState{account: ingestURL}, number(register, ingestURL, ""), registered, []string{subscribe, setNumber}},
		"messaging account previous":                  {metaState{account: previousURL}, number(register, ingestURL, previousURL), registered, []string{subscribe, setNumber}},
		"rotation beside a foreign messaging account": {metaState{number: previousURL, account: foreignURL}, number(register, ingestURL, previousURL), registered, []string{setNumber}},
		"release":         {metaState{number: ingestURL}, number(release, ingestURL, ""), released, []string{"number"}},
		"release free":    {metaState{}, number(release, ingestURL, ""), released, nil},
		"release foreign": {metaState{number: foreignURL}, number(release, ingestURL, ""), held, nil},
		"release beside a foreign messaging account": {metaState{number: ingestURL, account: foreignURL}, number(release, ingestURL, ""), released, []string{"number"}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, tc.state, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				wantReply(t, configure(t, executor, tc.request), tc.want)
				wantWrites(t, fake, tc.writes...)
			})
		})
	}
}

func TestInspectsTheAppsAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		state metaState
		want  *v1.InspectHookResponse
	}{
		// The fixture always holds a subscription to another webhook object.
		"free":     {metaState{number: foreignURL, account: foreignURL}, &v1.InspectHookResponse{}},
		"set":      {metaState{app: endpointURL, fields: bothFields}, &v1.InspectHookResponse{Url: endpointURL}},
		"foreign":  {metaState{app: foreignURL, fields: bothFields}, &v1.InspectHookResponse{Url: foreignURL}},
		"inactive": {metaState{app: foreignURL, inactive: true}, &v1.InspectHookResponse{Url: foreignURL}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, tc.state, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				wantReply(t, inspect(t, executor, nil), tc.want)
				wantWrites(t, fake)
			})
		})
	}
}

func TestSetsTheAppsAddress(t *testing.T) {
	ours := metaState{app: endpointURL, fields: bothFields}
	for name, tc := range map[string]struct {
		state   metaState
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		writes  []string
	}{
		"free":     {metaState{}, app(register, endpointURL, ""), registered, []string{setApp + "messages,user_preferences"}},
		"matching": {ours, app(register, endpointURL, ""), registered, nil},
		"missing fields": {
			metaState{app: endpointURL, fields: []string{"account_update", "messages"}}, app(register, endpointURL, ""), registered,
			[]string{setApp + "account_update,messages,user_preferences"},
		},
		"inactive": {metaState{app: endpointURL, fields: bothFields, inactive: true}, app(register, endpointURL, ""), registered, []string{setApp + "messages,user_preferences"}},
		"foreign":  {metaState{app: foreignURL}, app(register, endpointURL, ""), held, nil},
		"rotation": {
			metaState{app: previousURL, fields: []string{"account_update"}}, app(register, endpointURL, previousURL), registered,
			[]string{setApp + "account_update,messages,user_preferences"},
		},
		"release":         {ours, app(release, endpointURL, ""), released, []string{"unsubscribe whatsapp_business_account"}},
		"release free":    {metaState{}, app(release, endpointURL, ""), released, nil},
		"release foreign": {metaState{app: foreignURL}, app(release, endpointURL, ""), held, nil},
	} {
		t.Run(name, func(t *testing.T) {
			tc.state.number = foreignURL
			hooks(t, tc.state, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				wantReply(t, configure(t, executor, tc.request), tc.want)
				wantWrites(t, fake, tc.writes...)
				if fake.number != foreignURL {
					t.Errorf("the number's address changed to %q", fake.number)
				}
			})
		})
	}
}

// A write Meta refuses leaves the caller to show the address and verify token to paste: the request
// is refused, with Meta's code.
func TestARefusedRegistrationIsManual(t *testing.T) {
	for name, tc := range map[string]struct {
		refused string
		answer  refusal
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		writes  []string
	}{
		"app":        {"POST subscriptions", refusal{400, 2200}, app(register, endpointURL, ""), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: 2200}}, []string{setApp + "messages,user_preferences"}},
		"app denied": {"POST subscriptions", refusal{403, 200}, app(register, endpointURL, ""), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: 200}}, []string{setApp + "messages,user_preferences"}},
		"number":     {"POST number", refusal{400, 100}, number(register, ingestURL, ""), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: 100}}, []string{subscribe, setNumber}},
		// The number's address is not set without the subscription.
		"subscription": {"POST subscribed_apps", refusal{403, 10}, number(register, ingestURL, ""), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, ErrorCode: 10}}, []string{subscribe}},
		"throttled": {
			"POST subscriptions", refusal{400, 4}, app(register, endpointURL, ""),
			&v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED, ErrorCode: 4}}, []string{setApp + "messages,user_preferences"},
		},
		"outage": {
			"POST number", refusal{500, 1}, number(register, ingestURL, ""),
			&v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, ErrorCode: 1}}, []string{subscribe, setNumber},
		},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, metaState{refuse: map[string]refusal{tc.refused: tc.answer}}, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				wantReply(t, configure(t, executor, tc.request), tc.want)
				wantWrites(t, fake, tc.writes...)
			})
		})
	}
}

// A release answering no issue means done, so a refused one reports an issue.
func TestARefusedReleaseIsAnIssue(t *testing.T) {
	state := metaState{app: endpointURL, refuse: map[string]refusal{"DELETE subscriptions": {403, 200}}}
	hooks(t, state, func(t *testing.T, executor integrations.Executor, _ *metaHooks) {
		wantReply(t, configure(t, executor, app(release, endpointURL, "")),
			&v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, ErrorCode: 200}})
	})
}

func TestAFailedReadWritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		refused string
		answer  refusal
		use     map[string]string
		issue   v1.IssueKind
	}{
		"number, revoked token":  {"GET number", refusal{401, 190}, settings, badToken},
		"number, unknown":        {"GET number", refusal{400, 100}, settings, setup},
		"number, outage":         {"GET number", refusal{502, 1}, settings, later},
		"app, wrong app secret":  {"GET subscriptions", refusal{401, 190}, nil, badToken},
		"app, throttled":         {"GET subscriptions", refusal{429, 4}, nil, slowDown},
		"app, permission denied": {"GET subscriptions", refusal{403, 200}, nil, denied},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, metaState{refuse: map[string]refusal{tc.refused: tc.answer}}, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
				code := int32(tc.answer.code)
				wantReply(t, inspect(t, executor, tc.use), &v1.InspectHookResponse{Issue: &v1.Issue{Kind: tc.issue, ErrorCode: code}})
				for _, action := range []v1.HookAction{register, release} {
					request := app(action, endpointURL, "")
					if tc.use != nil {
						request = number(action, ingestURL, "")
					}
					wantReply(t, configure(t, executor, request), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: tc.issue, ErrorCode: code}})
				}
				wantWrites(t, fake)
			})
		})
	}
}

func TestHookSetupNeedsItsValues(t *testing.T) {
	hooks(t, metaState{}, func(t *testing.T, executor integrations.Executor, fake *metaHooks) {
		noSecret := number(register, ingestURL, "")
		noSecret.Secret = ""
		wantReply(t, configure(t, executor, noSecret), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: setup}})
		partial := number(register, ingestURL, "")
		partial.Settings = map[string]string{"phoneNumberId": numberID}
		wantReply(t, configure(t, executor, partial), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: setup}})
		for field, request := range map[string]*v1.ConfigureHookRequest{
			"accessToken": number(register, ingestURL, ""), "appId": app(register, endpointURL, ""),
			"appSecret": app(register, endpointURL, ""), "verifyToken": app(register, endpointURL, ""),
		} {
			request.Account = account(without(credentials, field))
			wantReply(t, configure(t, executor, request), &v1.ConfigureHookResponse{Issue: &v1.Issue{Kind: badToken}})
		}
		wantWrites(t, fake)
	})
}

func without(values map[string]string, field string) map[string]string {
	out := map[string]string{}
	for key, value := range values {
		if key != field {
			out[key] = value
		}
	}
	return out
}

func TestDeclaresHookSetup(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		providers, err := executor.ListProviders(t.Context())
		if err != nil || len(providers) != 1 || !slices.Contains(providers[0].GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP) {
			t.Fatalf("want hook setup declared, got %v, %v", providers, err)
		}
	})
}
