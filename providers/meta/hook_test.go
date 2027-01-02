package meta_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ingestURL   = "https://example.com/in/new-key"
	previousURL = "https://example.com/in/old-key"
	endpointURL = "https://example.com/connections/meta"
	foreignURL  = "https://other.example.com/whatsapp"
	hookSecret  = "secret-ingest-verify-token"
)

const (
	register = v1.HookAction_HOOK_ACTION_REGISTER
	release  = v1.HookAction_HOOK_ACTION_RELEASE
)

// callbacks is the callback configuration Meta keeps for one number and its app.
type callbacks struct {
	// number and account are the alternate callbacks of the number and its Messaging account.
	number, account string
	// app is the app's subscription to WhatsApp, none while its callback is empty.
	app      string
	fields   []string
	inactive bool
	// refuse answers a call in place of Meta, which then changes nothing.
	refuse map[string]reply
}

// answer does what Meta does with a request.
func (c *callbacks) answer(req *http.Request) reply {
	call := req.Method + " " + req.URL.Path
	if refused, ok := c.refuse[call]; ok {
		return refused
	}
	body, _ := io.ReadAll(req.Body)
	switch call {
	case getNumber:
		return reply{body: jsontest.Of(object{"id": numberID, "webhook_configuration": object{
			"phone_number": c.number, "whatsapp_business_account": c.account, "application": c.app,
		}})}
	case getApp:
		data := list{object{"object": "page", "callback_url": foreignURL, "active": true, "fields": list{"feed"}}}
		if c.app != "" {
			fields := list{}
			for _, field := range c.fields {
				fields = append(fields, object{"name": field, "version": "v27.0"})
			}
			data = append(data, object{"object": "whatsapp_business_account", "callback_url": c.app, "active": !c.inactive, "fields": fields})
		}
		return reply{body: jsontest.Of(object{"data": data})}
	case setNumber:
		var write struct {
			Configuration struct {
				URL string `json:"override_callback_uri"`
			} `json:"webhook_configuration"`
		}
		if json.Unmarshal(body, &write) != nil {
			return refusal(400, 100)
		}
		c.number = write.Configuration.URL
	case subscribeAccount:
		c.account = ""
	case setApp:
		form, _ := url.ParseQuery(string(body))
		c.app, c.fields, c.inactive = form.Get("callback_url"), strings.Split(form.Get("fields"), ","), false
	case removeApp:
		c.app, c.fields = "", nil
	default:
		return reply{status: http.StatusNotFound}
	}
	return reply{body: `{"success":true}`}
}

// hooks runs a case embedded and over gRPC, each against Meta in the given state.
func hooks(t *testing.T, state callbacks, run func(t *testing.T, executor integrations.Executor, g *graph, held *callbacks)) {
	t.Helper()
	each(t, nil, func(t *testing.T, executor integrations.Executor, g *graph) {
		held := state
		g.answer = held.answer
		run(t, executor, g, &held)
	})
}

// inspect reads the number's address with the sender's settings, the app's without them.
func inspect(t *testing.T, executor integrations.Executor, use map[string]string) *v1.InspectHookResponse {
	t.Helper()
	response, err := executor.InspectHook(t.Context(), &v1.InspectHookRequest{Account: account(credentials), Settings: use})
	require.NoError(t, err)
	return response
}

func configure(t *testing.T, executor integrations.Executor, request *v1.ConfigureHookRequest) *v1.ConfigureHookResponse {
	t.Helper()
	response, err := executor.ConfigureHook(t.Context(), request)
	require.NoError(t, err)
	return response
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

func failed(kind v1.IssueKind, code int) *v1.ConfigureHookResponse {
	return &v1.ConfigureHookResponse{Issue: issue(kind, code)}
}

// The requests about an address, each whole.
var (
	readNumber = request{call: getNumber, query: url.Values{"fields": {"webhook_configuration"}}}
	readApp    = request{call: getApp, query: url.Values{}}
	subscribe  = request{call: subscribeAccount, query: url.Values{}}
	// pointNumber gives the number the caller's address, and freeNumber takes it away.
	pointNumber = writeNumber(object{"override_callback_uri": ingestURL, "verify_token": hookSecret})
	freeNumber  = writeNumber(object{"override_callback_uri": ""})
	unsubscribe = request{call: removeApp, query: url.Values{"object": {"whatsapp_business_account"}}}
)

func writeNumber(configuration object) request {
	return request{
		call: setNumber, query: url.Values{}, media: "application/json", body: jsontest.Of(object{"webhook_configuration": configuration}),
	}
}

// pointApp gives the app the caller's address for these fields.
func pointApp(fields string) request {
	return request{call: setApp, query: url.Values{}, media: "application/x-www-form-urlencoded", body: url.Values{
		"object": {"whatsapp_business_account"}, "callback_url": {endpointURL}, "verify_token": {verify}, "fields": {fields}, "include_values": {"true"},
	}.Encode()}
}

// wantSent checks every request Meta was sent, in order.
func wantSent(t *testing.T, g *graph, want ...request) {
	t.Helper()
	calls := []string{}
	for _, request := range want {
		calls = append(calls, request.call)
	}
	require.Equal(t, calls, g.calls())
	for i, got := range g.sent() {
		if want[i].media == "application/json" {
			jsontest.Same(t, []byte(got.body), want[i].body)
			got.body = want[i].body
		}
		assert.Equal(t, want[i], got)
	}
}

const bothFields = "messages,user_preferences"

func subscribed(fields string) []string { return strings.Split(fields, ",") }

func TestInspectsTheNumbersAddress(t *testing.T) {
	for name, test := range map[string]struct {
		state callbacks
		want  *v1.InspectHookResponse
	}{
		"free": {callbacks{}, &v1.InspectHookResponse{}},
		// The app's address does not hold the number's: the number's own comes first.
		"app set":                    {callbacks{app: foreignURL}, &v1.InspectHookResponse{}},
		"set":                        {callbacks{number: ingestURL}, &v1.InspectHookResponse{Url: ingestURL}},
		"foreign":                    {callbacks{number: foreignURL}, &v1.InspectHookResponse{Url: foreignURL}},
		"messaging account's":        {callbacks{account: foreignURL}, &v1.InspectHookResponse{HeldElsewhere: true}},
		"overrides messaging accnt.": {callbacks{number: ingestURL, account: foreignURL}, &v1.InspectHookResponse{Url: ingestURL}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, test.state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, inspect(t, executor, settings))
				wantSent(t, g, readNumber)
			})
		})
	}
}

func TestSetsTheNumbersAddress(t *testing.T) {
	for name, test := range map[string]struct {
		state   callbacks
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		writes  []request
	}{
		"free":                      {callbacks{}, number(register, ingestURL, ""), registered, []request{subscribe, pointNumber}},
		"matching":                  {callbacks{number: ingestURL}, number(register, ingestURL, ""), registered, nil},
		"foreign":                   {callbacks{number: foreignURL}, number(register, ingestURL, ""), held, nil},
		"rotation":                  {callbacks{number: previousURL}, number(register, ingestURL, previousURL), registered, []request{subscribe, pointNumber}},
		"rotation of a foreign one": {callbacks{number: foreignURL}, number(register, ingestURL, previousURL), held, nil},
		// Subscribing the app would remove the Messaging account's address.
		"messaging account held":                      {callbacks{account: foreignURL}, number(register, ingestURL, ""), held, nil},
		"messaging account is ours":                   {callbacks{account: ingestURL}, number(register, ingestURL, ""), registered, []request{subscribe, pointNumber}},
		"messaging account previous":                  {callbacks{account: previousURL}, number(register, ingestURL, previousURL), registered, []request{subscribe, pointNumber}},
		"rotation beside a foreign messaging account": {callbacks{number: previousURL, account: foreignURL}, number(register, ingestURL, previousURL), registered, []request{pointNumber}},
		"release":         {callbacks{number: ingestURL}, number(release, ingestURL, ""), released, []request{freeNumber}},
		"release free":    {callbacks{}, number(release, ingestURL, ""), released, nil},
		"release foreign": {callbacks{number: foreignURL}, number(release, ingestURL, ""), held, nil},
		"release beside a foreign messaging account": {callbacks{number: ingestURL, account: foreignURL}, number(release, ingestURL, ""), released, []request{freeNumber}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, test.state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, configure(t, executor, test.request))
				wantSent(t, g, append([]request{readNumber}, test.writes...)...)
			})
		})
	}
}

func TestInspectsTheAppsAddress(t *testing.T) {
	for name, test := range map[string]struct {
		state callbacks
		want  *v1.InspectHookResponse
	}{
		// Meta always holds a subscription to another webhook object.
		"free":     {callbacks{number: foreignURL, account: foreignURL}, &v1.InspectHookResponse{}},
		"set":      {callbacks{app: endpointURL, fields: subscribed(bothFields)}, &v1.InspectHookResponse{Url: endpointURL}},
		"foreign":  {callbacks{app: foreignURL, fields: subscribed(bothFields)}, &v1.InspectHookResponse{Url: foreignURL}},
		"inactive": {callbacks{app: foreignURL, inactive: true}, &v1.InspectHookResponse{Url: foreignURL}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, test.state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, inspect(t, executor, nil))
				wantSent(t, g, readApp)
			})
		})
	}
}

func TestSetsTheAppsAddress(t *testing.T) {
	ours := callbacks{app: endpointURL, fields: subscribed(bothFields)}
	for name, test := range map[string]struct {
		state   callbacks
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		writes  []request
	}{
		"free":     {callbacks{}, app(register, endpointURL, ""), registered, []request{pointApp(bothFields)}},
		"matching": {ours, app(register, endpointURL, ""), registered, nil},
		"missing fields": {
			callbacks{app: endpointURL, fields: subscribed("account_update,messages")}, app(register, endpointURL, ""), registered,
			[]request{pointApp("account_update,messages,user_preferences")},
		},
		"inactive": {
			callbacks{app: endpointURL, fields: subscribed(bothFields), inactive: true}, app(register, endpointURL, ""), registered,
			[]request{pointApp(bothFields)},
		},
		"foreign": {callbacks{app: foreignURL}, app(register, endpointURL, ""), held, nil},
		"rotation": {
			callbacks{app: previousURL, fields: subscribed("account_update")}, app(register, endpointURL, previousURL), registered,
			[]request{pointApp("account_update,messages,user_preferences")},
		},
		"release":         {ours, app(release, endpointURL, ""), released, []request{unsubscribe}},
		"release free":    {callbacks{}, app(release, endpointURL, ""), released, nil},
		"release foreign": {callbacks{app: foreignURL}, app(release, endpointURL, ""), held, nil},
	} {
		t.Run(name, func(t *testing.T) {
			test.state.number = foreignURL
			hooks(t, test.state, func(t *testing.T, executor integrations.Executor, g *graph, held *callbacks) {
				same(t, test.want, configure(t, executor, test.request))
				wantSent(t, g, append([]request{readApp}, test.writes...)...)
				assert.Equal(t, foreignURL, held.number)
			})
		})
	}
}

// An answer without the app's subscriptions does not say that its address is free: registering on it could take
// another system's address, and a release would be told as done.
func TestUnknownSubscriptionsChangeNothing(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`} {
		state := callbacks{app: foreignURL, refuse: map[string]reply{getApp: {body: body}}}
		t.Run("inspect "+body, func(t *testing.T) {
			hooks(t, state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, &v1.InspectHookResponse{Issue: issue(later, 0)}, inspect(t, executor, nil))
				wantSent(t, g, readApp)
			})
		})
		for name, action := range map[string]v1.HookAction{"register": register, "release": release} {
			t.Run(name+" "+body, func(t *testing.T) {
				hooks(t, state, func(t *testing.T, executor integrations.Executor, g *graph, held *callbacks) {
					same(t, failed(later, 0), configure(t, executor, app(action, endpointURL, "")))
					wantSent(t, g, readApp)
					assert.Equal(t, foreignURL, held.app)
				})
			})
		}
	}
}

// A write Meta refuses leaves the caller to show the address and verify token to paste: the request
// is refused, with Meta's code.
func TestARefusedRegistrationIsManual(t *testing.T) {
	for name, test := range map[string]struct {
		call    string
		answer  reply
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		sent    []request
	}{
		"app":        {setApp, refusal(400, 2200), app(register, endpointURL, ""), failed(refused, 2200), []request{readApp, pointApp(bothFields)}},
		"app denied": {setApp, refusal(403, 200), app(register, endpointURL, ""), failed(refused, 200), []request{readApp, pointApp(bothFields)}},
		"number":     {setNumber, refusal(400, 100), number(register, ingestURL, ""), failed(refused, 100), []request{readNumber, subscribe, pointNumber}},
		// The number's address is not set without the subscription.
		"subscription": {subscribeAccount, refusal(403, 10), number(register, ingestURL, ""), failed(refused, 10), []request{readNumber, subscribe}},
		"throttled":    {setApp, refusal(400, 4), app(register, endpointURL, ""), failed(slowDown, 4), []request{readApp, pointApp(bothFields)}},
		"outage":       {setNumber, refusal(500, 1), number(register, ingestURL, ""), failed(later, 1), []request{readNumber, subscribe, pointNumber}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, callbacks{refuse: map[string]reply{test.call: test.answer}}, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, configure(t, executor, test.request))
				wantSent(t, g, test.sent...)
			})
		})
	}
}

// A release answering no issue means done, so one that did not happen reports an issue.
func TestARefusedReleaseIsAnIssue(t *testing.T) {
	for name, test := range map[string]struct {
		state   callbacks
		call    string
		answer  reply
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		sent    []request
	}{
		"app":             {callbacks{app: endpointURL}, removeApp, refusal(403, 200), app(release, endpointURL, ""), failed(denied, 200), []request{readApp, unsubscribe}},
		"app unconfirmed": {callbacks{app: endpointURL}, removeApp, reply{body: `{"success":false}`}, app(release, endpointURL, ""), failed(later, 0), []request{readApp, unsubscribe}},
		"app, no answer":  {callbacks{app: endpointURL}, removeApp, reply{lost: true}, app(release, endpointURL, ""), failed(later, 0), []request{readApp, unsubscribe}},
		"number":          {callbacks{number: ingestURL}, setNumber, refusal(403, 200), number(release, ingestURL, ""), failed(denied, 200), []request{readNumber, freeNumber}},
	} {
		t.Run(name, func(t *testing.T) {
			test.state.refuse = map[string]reply{test.call: test.answer}
			hooks(t, test.state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, configure(t, executor, test.request))
				wantSent(t, g, test.sent...)
			})
		})
	}
}

func TestAFailedReadWritesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		read         request
		status, code int
		use          map[string]string
		issue        v1.IssueKind
	}{
		"number, revoked token":  {readNumber, 401, 190, settings, badToken},
		"number, unknown":        {readNumber, 400, 100, settings, setup},
		"number, outage":         {readNumber, 502, 1, settings, later},
		"app, wrong app secret":  {readApp, 401, 190, nil, badToken},
		"app, throttled":         {readApp, 429, 4, nil, slowDown},
		"app, permission denied": {readApp, 403, 200, nil, denied},
	} {
		t.Run(name, func(t *testing.T) {
			state := callbacks{refuse: map[string]reply{test.read.call: refusal(test.status, test.code)}}
			hooks(t, state, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, &v1.InspectHookResponse{Issue: issue(test.issue, test.code)}, inspect(t, executor, test.use))
				for _, action := range []v1.HookAction{register, release} {
					request := app(action, endpointURL, "")
					if test.use != nil {
						request = number(action, ingestURL, "")
					}
					same(t, failed(test.issue, test.code), configure(t, executor, request))
				}
				wantSent(t, g, test.read, test.read, test.read)
			})
		})
	}
}

func TestHookSetupNeedsItsValues(t *testing.T) {
	lacking := func(request *v1.ConfigureHookRequest, field string) *v1.ConfigureHookRequest {
		request.Account = account(without(credentials, field))
		return request
	}
	noSecret := number(register, ingestURL, "")
	noSecret.Secret = ""
	partial := number(register, ingestURL, "")
	partial.Settings = without(settings, "messagingAccountId")
	for name, test := range map[string]struct {
		request *v1.ConfigureHookRequest
		want    *v1.ConfigureHookResponse
		sent    []request
	}{
		"no secret":            {noSecret, failed(setup, 0), []request{readNumber}},
		"no Messaging account": {partial, failed(setup, 0), nil},
		"no access token":      {lacking(number(register, ingestURL, ""), "accessToken"), failed(badToken, 0), nil},
		"no app id":            {lacking(app(register, endpointURL, ""), "appId"), failed(badToken, 0), nil},
		"no app secret":        {lacking(app(register, endpointURL, ""), "appSecret"), failed(badToken, 0), nil},
		"no verify token":      {lacking(app(register, endpointURL, ""), "verifyToken"), failed(badToken, 0), []request{readApp}},
	} {
		t.Run(name, func(t *testing.T) {
			hooks(t, callbacks{}, func(t *testing.T, executor integrations.Executor, g *graph, _ *callbacks) {
				same(t, test.want, configure(t, executor, test.request))
				wantSent(t, g, test.sent...)
			})
		})
	}
}

func TestDeclaresHookSetup(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		providers, err := executor.ListProviders(t.Context())
		require.NoError(t, err)
		require.Len(t, providers, 1)
		assert.Contains(t, providers[0].GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
	})
}
